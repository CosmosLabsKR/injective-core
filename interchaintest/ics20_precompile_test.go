package interchaintest

// TestICS20Precompile is the Docker-based end-to-end test for the ICS20 EVM
// precompile (0x…0068). Unlike the in-process unit/keeper/ibctesting tests in
// the main module, this drives the precompile through the *real production
// ingress path*: a Solidity contract (ICS20Caller) deployed via JSON-RPC on a
// live injectived node, whose EVM bytecode CALLs the precompile, with a cosmos
// relayer completing the cross-chain IBC leg to a counterparty chain.
//
// Requires Docker + two locally-built images:
//   - injectivelabs/injective-core:local       (InjectiveCoreImage; `make` it)
//   - the cosmos relayer image (pulled: ghcr.io/cosmos/relayer)
// Run with: make ictest-ics20-precompile
//
// Design: docs/02-design/features/ics20-precompile-e2e.design.md

import (
	"context"
	_ "embed"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/strangelove-ventures/interchaintest/v8"
	"github.com/strangelove-ventures/interchaintest/v8/chain/cosmos"
	"github.com/strangelove-ventures/interchaintest/v8/ibc"
	"github.com/strangelove-ventures/interchaintest/v8/relayer"
	"github.com/strangelove-ventures/interchaintest/v8/testreporter"
	"github.com/strangelove-ventures/interchaintest/v8/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/InjectiveLabs/injective-core/interchaintest/helpers"
)

//go:embed solidity/ICS20Caller.json
var ics20CallerArtifact []byte

// ics20CompiledContract is the {abi,bin} shape of solidity/ICS20Caller.json
// (forge-compiled offline from solidity/ICS20Caller.sol).
type ics20CompiledContract struct {
	ABI json.RawMessage `json:"abi"`
	Bin string          `json:"bin"`
}

func loadICS20Caller(t *testing.T) (abi.ABI, []byte) {
	t.Helper()
	var c ics20CompiledContract
	require.NoError(t, json.Unmarshal(ics20CallerArtifact, &c))
	parsed, err := abi.JSON(strings.NewReader(string(c.ABI)))
	require.NoError(t, err)
	return parsed, common.FromHex(c.Bin)
}

// ics20ChainSpec builds an EVM-enabled injective ChainSpec with a per-chain ID
// (InjectiveChainConfig hardcodes "injtest-1", so two chains must differ).
func ics20ChainSpec(chainID string) *interchaintest.ChainSpec {
	one, zero := 1, 0
	cfg := InjectiveChainConfig()
	cfg.ChainID = chainID
	return &interchaintest.ChainSpec{
		Name:          "injective",
		ChainName:     chainID,
		Version:       InjectiveCoreImage.Version,
		ChainConfig:   cfg,
		NumValidators: &one,
		NumFullNodes:  &zero,
	}
}

func TestICS20Precompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping docker e2e in -short mode")
	}
	ctx := context.Background()

	// --- Phase 1: two EVM-enabled injective chains + relayer ---
	cf := interchaintest.NewBuiltinChainFactory(zaptest.NewLogger(t), []*interchaintest.ChainSpec{
		ics20ChainSpec("injtest-1"), // chain A — we deploy + drive the contract here
		ics20ChainSpec("injtest-2"), // chain B — counterparty / voucher receiver
	})
	chains, err := cf.Chains(t.Name())
	require.NoError(t, err)
	chainA := chains[0].(*cosmos.CosmosChain)
	chainB := chains[1].(*cosmos.CosmosChain)

	client, network, releaseDocker := SetupDocker(t)
	defer releaseDocker()

	rf := interchaintest.NewBuiltinRelayerFactory(
		ibc.CosmosRly, zaptest.NewLogger(t),
		relayer.CustomDockerImage(IBCRelayerImage, IBCRelayerVersion, "100:1000"),
	)
	r := rf.Build(t, client, network)

	const pathName = "ics20-evm"
	eRep := testreporter.NewNopReporter().RelayerExecReporter(t)
	ic := interchaintest.NewInterchain().
		AddChain(chainA).
		AddChain(chainB).
		AddRelayer(r, "relayer").
		AddLink(interchaintest.InterchainLink{
			Chain1:  chainA,
			Chain2:  chainB,
			Relayer: r,
			Path:    pathName,
		})

	require.NoError(t, ic.Build(ctx, eRep, interchaintest.InterchainBuildOptions{
		TestName:         t.Name(),
		Client:           client,
		NetworkID:        network,
		SkipPathCreation: false, // create clients/connection/transfer channel
	}))
	t.Cleanup(func() { _ = ic.Close() })

	require.NoError(t, r.StartRelayer(ctx, eRep, pathName))
	t.Cleanup(func() { _ = r.StopRelayer(ctx, eRep) })

	// transfer channel on chain A (and its counterparty on B)
	channels, err := r.GetChannels(ctx, eRep, chainA.Config().ChainID)
	require.NoError(t, err)
	require.NotEmpty(t, channels)
	srcChannel := channels[0].ChannelID
	dstChannel := channels[0].Counterparty.ChannelID
	const transferPort = "transfer"

	// --- Phase 2: fund a deployer on A and a receiver on B ---
	// Build the deployer from an explicit BIP39 mnemonic so we can derive the
	// matching eth_secp256k1 key for the EVM tx (GetAndFundTestUsers does not
	// expose a usable mnemonic). The cosmos keyring key and the eth key derive
	// from the same mnemonic via Injective's EthSecp256k1 HD path → same address.
	fund := sdkmath.NewInt(1_000_000_000_000_000_000)
	deployerMnemonic := helpers.NewMnemonic()
	deployer, err := interchaintest.GetAndFundTestUserWithMnemonic(ctx, "ics20-deployer", deployerMnemonic, fund, chainA)
	require.NoError(t, err)
	receiver, err := interchaintest.GetAndFundTestUserWithMnemonic(ctx, "ics20-recv", helpers.NewMnemonic(), fund, chainB)
	require.NoError(t, err)

	// --- Phase 3: deploy ICS20Caller on chain A via JSON-RPC ---
	rpcURL, err := chainA.GetNode().GetHostAddress(ctx, "8545/tcp")
	require.NoError(t, err)
	ethClient, err := ethclient.Dial(rpcURL)
	require.NoError(t, err)
	t.Cleanup(ethClient.Close)

	// Ask the node for its actual EVM chain id (EIP-155) rather than deriving it
	// from the cosmos chain-id epoch — Injective's eth chain id (e.g. 1776) is not
	// the cosmos "-N" suffix.
	ethChainID, err := ethClient.ChainID(ctx)
	require.NoError(t, err)
	deployerKey, err := helpers.GenerateEthereumPrivateKey(deployerMnemonic)
	require.NoError(t, err)
	auth, err := bind.NewKeyedTransactorWithChainID(deployerKey, ethChainID)
	require.NoError(t, err)
	auth.Context = ctx
	auth.GasPrice = big.NewInt(160_000_000)

	callerABI, bytecode := loadICS20Caller(t)
	contractAddr, deployTx, contract, err := bind.DeployContract(auth, callerABI, bytecode, ethClient)
	require.NoError(t, err)
	deployRcpt, err := bind.WaitMined(ctx, ethClient, deployTx)
	require.NoError(t, err)
	require.EqualValues(t, ethtypes.ReceiptStatusSuccessful, deployRcpt.Status, "ICS20Caller deploy failed")
	t.Logf("ICS20Caller deployed at %s", contractAddr.Hex())

	// --- Phase 4: fund the contract with inj (it is the IBC sender, design §8.5) ---
	amount := sdkmath.NewInt(1_000_000)
	contractBech32, err := bech32.ConvertAndEncode(helpers.Bech32MainPrefix, contractAddr.Bytes())
	require.NoError(t, err)
	require.NoError(t, chainA.SendFunds(ctx, deployer.KeyName(), ibc.WalletAmount{
		Address: contractBech32,
		Denom:   helpers.InjectiveBondDenom,
		Amount:  amount,
	}))

	// === Case 1: doTransfer through the deployed contract → relay → voucher on B ===
	t.Run("transfer_roundtrip", func(t *testing.T) {
		// Timeout by timestamp (10 min ahead), with zero timeout height — avoids
		// depending on the counterparty client's revision number.
		timeoutTs := uint64(time.Now().Add(10 * time.Minute).UnixNano())
		tx, err := contract.Transact(auth, "doTransfer",
			transferPort, srcChannel, "inj", amount.BigInt(),
			receiver.FormattedAddress(),
			uint64(0), uint64(0), // no timeout height
			timeoutTs, "", // timeout by timestamp, memo
		)
		require.NoError(t, err)
		rcpt, err := bind.WaitMined(ctx, ethClient, tx)
		require.NoError(t, err)
		require.EqualValues(t, ethtypes.ReceiptStatusSuccessful, rcpt.Status, "doTransfer reverted")

		// contract balance escrowed away on chain A
		bal, err := chainA.GetBalance(ctx, contractBech32, helpers.InjectiveBondDenom)
		require.NoError(t, err)
		require.True(t, bal.IsZero(), "contract inj must be escrowed")

		// voucher minted on chain B after the relayer delivers the packet
		voucher := ibcVoucherDenom(transferPort, dstChannel, "inj")
		require.NoError(t, testutil.WaitForBlocks(ctx, 8, chainA, chainB))
		recvBal, err := chainB.GetBalance(ctx, receiver.FormattedAddress(), voucher)
		require.NoError(t, err)
		require.Equal(t, amount.String(), recvBal.String(), "receiver should hold the IBC voucher")
	})

	// === Case 2: transfer rejected under eth_call (readonly / STATICCALL) ===
	t.Run("transfer_readonly_rejected", func(t *testing.T) {
		var out []any
		err := contract.Call(&bind.CallOpts{Context: ctx, From: auth.From}, &out, "doTransfer",
			transferPort, srcChannel, "inj", big.NewInt(1),
			receiver.FormattedAddress(),
			uint64(1), uint64(100_000_000), uint64(0), "",
		)
		require.Error(t, err, "doTransfer via eth_call must revert (not readonly)")
	})

	// === Case 3: transfer over a nonexistent channel reverts ===
	t.Run("transfer_bad_channel_reverts", func(t *testing.T) {
		tx, err := contract.Transact(auth, "doTransfer",
			transferPort, "channel-404", "inj", big.NewInt(1),
			receiver.FormattedAddress(),
			uint64(1), uint64(100_000_000), uint64(0), "",
		)
		// Either the call errors, or the tx is mined with a failed (reverted) status.
		if err == nil {
			rcpt, werr := bind.WaitMined(ctx, ethClient, tx)
			require.NoError(t, werr)
			require.EqualValues(t, ethtypes.ReceiptStatusFailed, rcpt.Status, "bad-channel transfer must revert")
		}
	})
}

// ibcVoucherDenom computes the ibc/<HASH> denom for base "denom" received over
// (port, channel) — the same scheme ibc-go uses, without importing ibc-go here.
func ibcVoucherDenom(port, channel, denom string) string {
	full := fmt.Sprintf("%s/%s/%s", port, channel, denom)
	sum := sha256.Sum256([]byte(full))
	return "ibc/" + strings.ToUpper(hex.EncodeToString(sum[:]))
}
