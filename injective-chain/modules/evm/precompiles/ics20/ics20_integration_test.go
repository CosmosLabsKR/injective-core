package ics20_test

// PURPOSE (Layer 3 — black-box, package ics20_test):
// Integration tests that run the ICS20 precompile against a two-chain, in-memory
// ibc-go `ibctesting` harness (no Docker, no external relayer — `path.RelayPacket`
// relays in-process). This file merges what were previously two files (the IBC
// round-trip tests and the deployed-Solidity test) because both share the same
// two-chain harness (injChain / ibcTestApp / init below).
//
// It covers:
//   - the full cross-chain IBC round trip the precompile delegates to
//     (escrow on A -> voucher mint on B) and the timeout -> refund path;
//   - driving the precompile directly over an open channel to assert the
//     IBCTransfer EVM log and the zero-timeout guard boundary; and
//   - the real dApp ingress: a *deployed* ICS20Caller contract whose EVM bytecode
//     CALLs the precompile.
//
// Stateless input validation (readonly, bad input, unknown selector) lives in the
// single-app Layer-2 tests (ics20_keeper_test.go); pure ABI/gas unit tests live in
// the white-box ics20_test.go.

import (
	_ "embed"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v8/modules/core/02-client/types"
	ibctesting "github.com/cosmos/ibc-go/v8/testing"
	ibctestingtypes "github.com/cosmos/ibc-go/v8/testing/types"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	injapp "github.com/InjectiveLabs/injective-core/injective-chain/app"
	"github.com/InjectiveLabs/injective-core/injective-chain/app/config"
	ics20bindings "github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles/bindings/cosmos/precompile/ics20"
	ics20pc "github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles/ics20"
	"github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/statedb"
	evmtypes "github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/types"
)

// ---------------------------------------------------------------------------
// ibctesting harness
// ---------------------------------------------------------------------------

// ibcTestApp adapts *InjectiveApp to the ibctesting.TestingApp interface.
//
// InjectiveApp already implements every TestingApp method (GetBaseApp, GetIBCKeeper,
// GetTxConfig, AppCodec, ...) except for one mismatch: TestingApp requires
// GetStakingKeeper() to return ibctesting's StakingKeeper *interface*, whereas
// InjectiveApp returns the concrete type *stakingkeeper.Keeper. Go does not treat a
// method returning a concrete type as satisfying an interface method that returns an
// interface, so we embed the app and override just that one method.
type ibcTestApp struct {
	*injapp.InjectiveApp
}

func (a *ibcTestApp) GetStakingKeeper() ibctestingtypes.StakingKeeper {
	return a.InjectiveApp.GetStakingKeeper()
}

// init wires ibctesting to build InjectiveApp instances instead of the default
// ibc-go simapp. ibctesting calls DefaultTestingAppInit once per chain to obtain a
// fresh app and genesis; we replace that global function here.
func init() {
	// ibctesting mints/bonds the staking token with sdk.DefaultBondDenom and builds
	// the staking genesis with the same denom, so it must match the denom the chain
	// expects ("inj").
	sdk.DefaultBondDenom = "inj"

	ibctesting.DefaultTestingAppInit = func() (ibctesting.TestingApp, map[string]json.RawMessage) {
		cfg := config.DefaultConfig()
		// Each chain needs a unique home directory. The wasm VM takes an exclusive
		// lock on <home>/wasm, so two chains sharing a home would deadlock
		// ("Could not lock exclusive.lock").
		home, err := os.MkdirTemp("", "injchain-")
		if err != nil {
			panic(err)
		}
		cfg.Set(flags.FlagHome, home)
		// Do not pass the baseapp SetChainID option: leaving baseapp's chain-id empty
		// lets ibctesting use whatever chain-id it passes to InitChain.
		a := injapp.NewInjectiveApp(log.NewNopLogger(), dbm.NewMemDB(), nil, true, *cfg)
		return &ibcTestApp{a}, map[string]json.RawMessage(injapp.NewDefaultGenesisState())
	}
}

// injChain extracts the concrete *InjectiveApp from an ibctesting chain so tests can
// reach the real keepers (BankKeeper, TransferKeeper, EvmKeeper, ...).
func injChain(chain *ibctesting.TestChain) *injapp.InjectiveApp {
	return chain.App.(*ibcTestApp).InjectiveApp
}

// ---------------------------------------------------------------------------
// Cross-chain IBC round trip (Go MsgTransfer relayed in-process)
// ---------------------------------------------------------------------------

func TestICS20Precompile_IBCTransferRoundTrip(t *testing.T) {
	// --- Phase 1: spin up two in-memory chains and connect them ---
	// NewCoordinator builds n chains (each a fresh InjectiveApp via the init above).
	// NewTransferPath targets both transfer ports, and Setup creates the clients,
	// connection, and channel between the two chains.
	coord := ibctesting.NewCoordinator(t, 2)
	chainA := coord.GetChain(ibctesting.GetChainID(1))
	chainB := coord.GetChain(ibctesting.GetChainID(2))

	path := ibctesting.NewTransferPath(chainA, chainB)
	coord.Setup(path)

	amount := big.NewInt(1_000_000)
	sender := chainA.SenderAccount.GetAddress()   // account ibctesting funded with "inj"
	receiver := chainB.SenderAccount.GetAddress() // account that receives the voucher

	// --- Phase 2: send a transfer from chain A ---
	// This is the same MsgTransfer the precompile's transfer() handler builds from EVM
	// calldata, so relaying it exercises the exact same downstream path.
	msg := transfertypes.NewMsgTransfer(
		path.EndpointA.ChannelConfig.PortID,
		path.EndpointA.ChannelID,
		sdk.NewCoin("inj", sdkmath.NewIntFromBigInt(amount)),
		sender.String(),
		receiver.String(),
		clienttypes.NewHeight(1, 1000),
		0,
		"",
	)

	// SendMsgs signs and delivers the tx through chain A's full app (ante + msg
	// server) and commits a block. The emitted events carry the IBC packet.
	res, err := chainA.SendMsgs(msg)
	require.NoError(t, err, "transfer tx on chain A")

	packet, err := ibctesting.ParsePacketFromEvents(res.Events)
	require.NoError(t, err)

	// --- Phase 3: relay the packet in-process (no external relayer) ---
	// RelayPacket delivers the packet to chain B (RecvPacket), relays the ack back to
	// chain A, and advances both chains' blocks.
	require.NoError(t, path.RelayPacket(packet))

	// --- Phase 4: verify the voucher was minted on chain B ---
	// The received denom is prefixed with the destination port/channel
	// ("transfer/channel-0/inj") and stored as an ibc/<hash> denom.
	bApp := injChain(chainB)
	prefixedDenom := transfertypes.GetPrefixedDenom(packet.GetDestPort(), packet.GetDestChannel(), "inj")
	voucher := transfertypes.ParseDenomTrace(prefixedDenom)
	balance := bApp.BankKeeper.GetBalance(chainB.GetContext(), receiver, voucher.IBCDenom())
	require.Equal(t, amount.String(), balance.Amount.String(), "receiver should hold the IBC voucher")

	// Denom-trace lookups are intentionally not exposed by the precompile (served
	// by the chain's gRPC/LCD instead), so there is nothing further to query here.
}

// TestICS20Precompile_TimeoutRefund fills a test gap from worktree audit §4 (the
// post-timeout refund path). It sends the same MsgTransfer the precompile builds to
// trigger escrow, lets the counterparty chain pass the timeout height without
// receiving the packet, then proves the timeout via TimeoutPacket and checks that the
// escrowed funds are refunded.
//
// (As in the success round-trip test, the send is issued via SendMsgs — it is the
// same message precompile.transfer builds, so it follows the identical
// escrow/timeout/refund downstream path. ibctesting's timeout-proof flow requires the
// packet to be in a committed block.)
func TestICS20Precompile_TimeoutRefund(t *testing.T) {
	coord := ibctesting.NewCoordinator(t, 2)
	chainA := coord.GetChain(ibctesting.GetChainID(1))
	chainB := coord.GetChain(ibctesting.GetChainID(2))

	path := ibctesting.NewTransferPath(chainA, chainB)
	coord.Setup(path)

	aApp := injChain(chainA)
	port := path.EndpointA.ChannelConfig.PortID
	channel := path.EndpointA.ChannelID
	escrow := transfertypes.GetEscrowAddress(port, channel)

	amount := big.NewInt(1_000_000)
	sender := chainA.SenderAccount.GetAddress()
	receiver := chainB.SenderAccount.GetAddress()

	// Pick a timeout at a near-future height (relative to the counterparty chain) that
	// has not passed yet at send time but can soon be overtaken.
	timeoutHeight := clienttypes.GetSelfHeight(chainB.GetContext())
	timeoutHeight.RevisionHeight += 3

	msg := transfertypes.NewMsgTransfer(
		port, channel,
		sdk.NewCoin("inj", sdkmath.NewIntFromBigInt(amount)),
		sender.String(), receiver.String(),
		timeoutHeight, 0, "",
	)
	res, err := chainA.SendMsgs(msg)
	require.NoError(t, err, "transfer tx on chain A")

	packet, err := ibctesting.ParsePacketFromEvents(res.Events)
	require.NoError(t, err)

	// Verify the funds are escrowed.
	require.Equal(t, amount.String(),
		aApp.BankKeeper.GetBalance(chainA.GetContext(), escrow, "inj").Amount.String(),
		"funds must be escrowed after send")

	// Let the counterparty chain (B) pass the timeout height without receiving the
	// packet, then reflect that into chain A's client.
	coord.CommitNBlocks(chainB, 5)
	require.NoError(t, path.EndpointA.UpdateClient())

	// Prove the timeout -> OnTimeoutPacket -> escrow refund.
	require.NoError(t, path.EndpointA.TimeoutPacket(packet), "timeout proof on chain A")

	// Verify the escrow is emptied (i.e., refunded to the sender).
	require.True(t,
		aApp.BankKeeper.GetBalance(chainA.GetContext(), escrow, "inj").IsZero(),
		"escrowed funds must be refunded after timeout")
}

// ---------------------------------------------------------------------------
// Driving the precompile directly over an open channel (success paths)
// ---------------------------------------------------------------------------

// TestICS20Precompile_TransferEmitsIBCTransferEvent verifies the audit §4.4 fix:
// driving the precompile's transfer over an open channel emits the ABI `IBCTransfer`
// event as an EVM log on success, returns the packet sequence, and carries the memo
// through to the event. Two chains are started to open a channel, but no packet relay
// is needed — we only inspect the sending (chain A) StateDB.
func TestICS20Precompile_TransferEmitsIBCTransferEvent(t *testing.T) {
	coord := ibctesting.NewCoordinator(t, 2)
	chainA := coord.GetChain(ibctesting.GetChainID(1))
	chainB := coord.GetChain(ibctesting.GetChainID(2))

	path := ibctesting.NewTransferPath(chainA, chainB)
	coord.Setup(path)

	aApp := injChain(chainA)
	ctx := chainA.GetContext()

	// The precompile derives the sender from the EVM caller, so to make escrow
	// possible we use the address of chain A's sender account (which ibctesting funded
	// with "inj") directly as the EVM caller.
	sender := chainA.SenderAccount.GetAddress()
	callerEVM := common.BytesToAddress(sender.Bytes())

	sdb := statedb.New(ctx, aApp.GetEvmKeeper(), statedb.NewEmptyTxConfig(common.Hash{}))
	evm := &vm.EVM{
		StateDB: sdb,
		Context: vm.BlockContext{BlockNumber: big.NewInt(ctx.BlockHeight())},
	}

	pc := ics20pc.NewICS20Contract(aApp.TransferKeeper, storetypes.TransientGasConfig())

	abiObj, err := abi.JSON(strings.NewReader(ics20bindings.ICS20ModuleMetaData.ABI))
	require.NoError(t, err)

	amount := big.NewInt(1_000_000)
	const memo = "via-precompile" // non-empty, to assert it flows into the event
	input, err := abiObj.Pack("transfer",
		path.EndpointA.ChannelConfig.PortID,
		path.EndpointA.ChannelID,
		"inj", amount,
		chainB.SenderAccount.GetAddress().String(),
		abiHeight{RevisionNumber: 1, RevisionHeight: 1000},
		uint64(0), memo,
	)
	require.NoError(t, err)

	c := vm.NewContract(callerEVM, ics20Addr, uint256.NewInt(0), uint64(0), nil)
	c.Input = input

	out, err := pc.Run(evm, c, false)
	require.NoError(t, err, "transfer over an open channel should succeed")

	// The precompile returns the packet sequence; the channel's first packet is 1.
	retVals, err := abiObj.Methods["transfer"].Outputs.Unpack(out)
	require.NoError(t, err)
	require.Equal(t, uint64(1), retVals[0].(uint64), "first packet sequence")

	logs := sdb.Logs()
	require.Len(t, logs, 1, "exactly one IBCTransfer log expected")

	got := logs[0]
	require.Equal(t, ics20Addr, got.Address, "log must be emitted from the precompile address")
	require.Len(t, got.Topics, 2, "IBCTransfer has signature topic + indexed sender")
	require.Equal(t, abiObj.Events["IBCTransfer"].ID, got.Topics[0], "topic[0] = event signature")
	require.Equal(t, common.BytesToHash(callerEVM.Bytes()), got.Topics[1], "topic[1] = indexed sender")

	// Decode the non-indexed args (receiver, sourcePort, sourceChannel, denom, amount,
	// memo) and verify the payload matches the input.
	unpacked, err := abiObj.Events["IBCTransfer"].Inputs.NonIndexed().Unpack(got.Data)
	require.NoError(t, err)
	require.Equal(t, chainB.SenderAccount.GetAddress().String(), unpacked[0])
	require.Equal(t, path.EndpointA.ChannelConfig.PortID, unpacked[1])
	require.Equal(t, path.EndpointA.ChannelID, unpacked[2])
	require.Equal(t, "inj", unpacked[3])
	require.Equal(t, amount, unpacked[4])
	require.Equal(t, memo, unpacked[5])
}

// TestICS20Precompile_TransferAllowsTimestampOnlyTimeout pins down the boundary of
// the 0/0 guard: a timeout height of {0,0} must still be accepted as long as a
// timestamp is set. Rejection happens only when height AND timestamp are both zero; a
// zero height alone is fine (the timestamp provides the timeout).
func TestICS20Precompile_TransferAllowsTimestampOnlyTimeout(t *testing.T) {
	coord := ibctesting.NewCoordinator(t, 2)
	chainA := coord.GetChain(ibctesting.GetChainID(1))
	chainB := coord.GetChain(ibctesting.GetChainID(2))

	path := ibctesting.NewTransferPath(chainA, chainB)
	coord.Setup(path)

	aApp := injChain(chainA)
	ctx := chainA.GetContext()

	sender := chainA.SenderAccount.GetAddress()
	callerEVM := common.BytesToAddress(sender.Bytes())

	sdb := statedb.New(ctx, aApp.GetEvmKeeper(), statedb.NewEmptyTxConfig(common.Hash{}))
	evm := &vm.EVM{
		StateDB: sdb,
		Context: vm.BlockContext{BlockNumber: big.NewInt(ctx.BlockHeight())},
	}
	pc := ics20pc.NewICS20Contract(aApp.TransferKeeper, storetypes.TransientGasConfig())

	abiObj, err := abi.JSON(strings.NewReader(ics20bindings.ICS20ModuleMetaData.ABI))
	require.NoError(t, err)

	// Timeout height = {0,0}, only a future timestamp is set.
	futureTimeout := uint64(chainB.GetContext().BlockTime().Add(time.Hour).UnixNano())
	input, err := abiObj.Pack("transfer",
		path.EndpointA.ChannelConfig.PortID,
		path.EndpointA.ChannelID,
		"inj", big.NewInt(1_000_000),
		chainB.SenderAccount.GetAddress().String(),
		abiHeight{RevisionNumber: 0, RevisionHeight: 0},
		futureTimeout, "",
	)
	require.NoError(t, err)

	c := vm.NewContract(callerEVM, ics20Addr, uint256.NewInt(0), uint64(0), nil)
	c.Input = input

	_, err = pc.Run(evm, c, false)
	require.NoError(t, err,
		"height 0/0 with a timestamp must be accepted; only 0/0 height AND 0 timestamp is rejected")
}

// ---------------------------------------------------------------------------
// Real dApp ingress: deployed Solidity bytecode CALLs the precompile
// ---------------------------------------------------------------------------

// Embed ICS20Caller's compiled artifact (ABI + bytecode) into the test binary. The
// source is interchaintest/solidity/ICS20Caller.sol, compiled with forge into
// testdata/ICS20Caller.json. This way the test can deploy from the embedded bytecode
// alone, without needing solc/forge at test time.
//
//go:embed testdata/ICS20Caller.json
var ics20CallerJSON []byte

// compiledContract is the shape of testdata/ICS20Caller.json (abi + bin hex string).
type compiledContract struct {
	ABI json.RawMessage `json:"abi"`
	Bin string          `json:"bin"`
}

// loadICS20Caller parses the embedded JSON and returns (call ABI, deploy bytecode).
func loadICS20Caller(t *testing.T) (abi.ABI, []byte) {
	t.Helper()
	var c compiledContract
	require.NoError(t, json.Unmarshal(ics20CallerJSON, &c))
	parsed, err := abi.JSON(strings.NewReader(string(c.ABI)))
	require.NoError(t, err)
	return parsed, common.FromHex(c.Bin) // "0x..." hex -> raw bytes
}

// deploySol deploys raw bytecode to the EVM and returns the created contract address.
// Same pattern as the erc20 module's DeploySmartContract: to=nil (contract creation),
// gasPrice=1, From set to the cosmos account bytes (= 20-byte eth address).
func deploySol(t *testing.T, app *injapp.InjectiveApp, ctx sdk.Context, from sdk.AccAddress, bytecode []byte) common.Address {
	t.Helper()
	// The EVM nonce equals the account sequence; the created address is computed from
	// the same nonce.
	nonce, err := app.AccountKeeper.GetSequence(ctx, from)
	require.NoError(t, err)

	// to=nil -> contract-creation tx. The input is the constructor bytecode.
	msg := evmtypes.NewTx(nil, nonce, nil, nil, 3_000_000, big.NewInt(1), nil, nil, bytecode, nil)
	msg.From = from.Bytes()

	// ApplyTransaction runs the actual EVM execution (including the constructor) and
	// commits state.
	res, err := app.GetEvmKeeper().ApplyTransaction(ctx, msg)
	require.NoError(t, err)
	require.Empty(t, res.VmError, "deploy reverted")

	// CREATE address = keccak(rlp(sender, nonce))[12:], using the same nonce as above.
	return crypto.CreateAddress(common.BytesToAddress(from.Bytes()), nonce)
}

// callSol sends an EVM tx with calldata to `to` (the deployed contract). The EVM runs
// `to`'s bytecode, which internally issues a CALL/STATICCALL to the precompile — this
// is the "real EVM path" rather than a "direct Go call". Returns (ABI-encoded return
// bytes, VM error string).
func callSol(t *testing.T, app *injapp.InjectiveApp, ctx sdk.Context, from sdk.AccAddress, to common.Address, data []byte) ([]byte, string) {
	t.Helper()
	nonce, err := app.AccountKeeper.GetSequence(ctx, from)
	require.NoError(t, err)

	// to != nil -> normal contract-call tx.
	msg := evmtypes.NewTx(nil, nonce, &to, nil, 3_000_000, big.NewInt(1), nil, nil, data, nil)
	msg.From = from.Bytes()

	res, err := app.GetEvmKeeper().ApplyTransaction(ctx, msg)
	require.NoError(t, err)
	return res.Ret, res.VmError // a non-empty VmError means the contract reverted
}

// NOTE: the read (query) methods (denomTraces/denomHash/denomTrace) were intentionally
// removed from the precompile (surface minimization; the standard gRPC/LCD serves
// them). So there is no longer a test that calls the countTraces/hashByPath/traceByHash
// methods still present in ICS20Caller.sol via Solidity — the precompile reverts on
// those unknown selectors. Only the Solidity-initiated write (transfer) path is
// verified below.

// TestICS20Precompile_TransferFromDeployedSolidity drives the write path from Solidity:
// the deployed ICS20Caller.doTransfer() bytecode issues a CALL to precompile.transfer,
// starting a real IBC transfer (escrow + packet creation).
//
// Key point: the precompile fixes the sender to contract.Caller() (= the calling
// ICS20Caller contract address) (design §8.5). So escrow must come from the
// contract's own balance, not the EOA — hence we first fund the contract with inj,
// then check after the transfer that the contract's balance moved to the escrow
// address.
func TestICS20Precompile_TransferFromDeployedSolidity(t *testing.T) {
	coord := ibctesting.NewCoordinator(t, 2)
	chainA := coord.GetChain(ibctesting.GetChainID(1))
	chainB := coord.GetChain(ibctesting.GetChainID(2))

	path := ibctesting.NewTransferPath(chainA, chainB)
	coord.Setup(path) // open a transfer channel (channel-0) on chain A

	aApp := injChain(chainA)
	// Note: chainA.GetContext() builds a fresh uncached context on every call, so we
	// grab it once and reuse it so fund/deploy/call/query all see the same state.
	ctx := chainA.GetContext()
	deployer := chainA.SenderAccount.GetAddress() // tx sender and gas payer (EOA)

	// 1) Deploy ICS20Caller on chain A.
	callerABI, bytecode := loadICS20Caller(t)
	callerAddr := deploySol(t, aApp, ctx, deployer, bytecode)
	// Treat the contract's 20-byte EVM address directly as a cosmos account address
	// (injective addresses are 20 bytes, compatible with eth addresses).
	contractAcc := sdk.AccAddress(callerAddr.Bytes())

	// 2) Fund the contract address with the inj to be escrowed.
	//    precompile.transfer fixes the sender to contract.Caller(), so in this flow the
	//    escrow source is the contract itself, not the EOA -> the contract must hold funds.
	amount := sdkmath.NewInt(1_000_000)
	require.NoError(t, aApp.BankKeeper.SendCoins(
		ctx, deployer, contractAcc, sdk.NewCoins(sdk.NewCoin("inj", amount)),
	))
	// Right after funding, contract balance == amount (baseline to contrast with the
	// post-transfer zero).
	require.Equal(t, amount, aApp.BankKeeper.GetBalance(ctx, contractAcc, "inj").Amount)

	// 3) Call doTransfer() -> the contract bytecode issues a CALL to precompile.transfer.
	//    This is the crux of the test: the transfer starts from "deployed Solidity",
	//    not from Go.
	port := path.EndpointA.ChannelConfig.PortID // "transfer"
	channel := path.EndpointA.ChannelID         // "channel-0" (opened by coord.Setup)
	input, err := callerABI.Pack("doTransfer",
		port, channel, "inj", amount.BigInt(),
		chainB.SenderAccount.GetAddress().String(), // receiver (chain B account)
		uint64(1), uint64(10_000), // timeout height: revisionNumber=1, revisionHeight=10000
		uint64(0), "", // timeoutTimestamp=0, memo=""
	)
	require.NoError(t, err)

	ret, vmErr := callSol(t, aApp, ctx, deployer, callerAddr, input)
	require.Empty(t, vmErr, "doTransfer reverted") // the transfer must succeed without a revert

	// Verify the return value: doTransfer returns the IBC packet sequence the precompile
	// returned. As the channel's first packet, it must be 1.
	seqOut, err := callerABI.Methods["doTransfer"].Outputs.Unpack(ret)
	require.NoError(t, err)
	require.Equal(t, uint64(1), seqOut[0].(uint64), "first packet sequence")

	// 4) Verify escrow (demonstrating the design §8.5 caller derivation):
	//    - the contract balance must be 0 (its own funds left).
	//    - the escrow account for this port/channel must hold the amount.
	require.True(t, aApp.BankKeeper.GetBalance(ctx, contractAcc, "inj").IsZero(),
		"contract balance must be escrowed away")
	escrow := transfertypes.GetEscrowAddress(port, channel)
	require.Equal(t, amount, aApp.BankKeeper.GetBalance(ctx, escrow, "inj").Amount,
		"escrow account must hold the transferred amount")

	// 5) Confirm via events that a real IBC packet was created.
	//    The send_packet event emitted from the precompile's native action propagates
	//    executeNativeAction -> StateDB.Commit -> origCtx.EventManager and surfaces as
	//    an event on this ctx.
	//    (Cross-chain voucher minting on the receiving side needs a block commit + client
	//     proof, so that is covered by the round-trip test above; here we verify up to
	//     the sending side.)
	pkt, err := ibctesting.ParsePacketFromEvents(ctx.EventManager().ABCIEvents())
	require.NoError(t, err, "a send_packet event must be emitted")
	require.Equal(t, uint64(1), pkt.Sequence)
	require.Equal(t, channel, pkt.SourceChannel)
}
