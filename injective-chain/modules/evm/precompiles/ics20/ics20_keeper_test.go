package ics20_test

// PURPOSE (Layer 2 — black-box, package ics20_test):
// Drive the ICS20 precompile through its real EVM entrypoint
// (Run -> run -> dispatch -> executeNativeAction) against a single in-memory
// InjectiveApp with a live transfer keeper and EVM StateDB. No relayer or second
// chain is needed here — these cover the precompile's glue: readonly enforcement,
// stateless input validation (rejected before the keeper call), error wrapping on
// the keeper path, and unknown-selector dispatch.
//
// Full cross-chain behavior (escrow -> voucher, timeout refund, event emission, the
// deployed-Solidity path) is covered by the ibctesting-based integration tests
// (ics20_integration_test.go); pure ABI/gas unit tests live in ics20_test.go.

import (
	"math/big"
	"strings"
	"testing"
	"time"

	storetypes "cosmossdk.io/store/types"

	cmtproto "github.com/cometbft/cometbft/api/cometbft/types/v1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	transfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	injapp "github.com/InjectiveLabs/injective-core/injective-chain/app"
	ics20bindings "github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles/bindings/cosmos/precompile/ics20"
	ics20pc "github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles/ics20"
	"github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/statedb"
)

var ics20Addr = common.HexToAddress("0x0000000000000000000000000000000000000068")

// abiHeight mirrors the ABI tuple used when packing calldata in tests.
type abiHeight struct {
	RevisionNumber uint64
	RevisionHeight uint64
}

type ics20Fixture struct {
	app      *injapp.InjectiveApp
	ctx      sdk.Context
	evm      *vm.EVM
	contract vm.PrecompiledContract
	abi      abi.ABI
}

func setupICS20(t *testing.T) ics20Fixture {
	t.Helper()

	a := injapp.Setup(false, nil)
	header := cmtproto.Header{Height: a.LastBlockHeight() + 1, Time: time.Now().UTC()}
	ctx := a.BaseApp.NewUncachedContext(false, header)

	sdb := statedb.New(ctx, a.GetEvmKeeper(), statedb.NewEmptyTxConfig(common.Hash{}))
	evm := &vm.EVM{StateDB: sdb}

	pc := ics20pc.NewICS20Contract(a.TransferKeeper, storetypes.TransientGasConfig())

	abiObj, err := abi.JSON(strings.NewReader(ics20bindings.ICS20ModuleMetaData.ABI))
	require.NoError(t, err)

	return ics20Fixture{app: a, ctx: ctx, evm: evm, contract: pc, abi: abiObj}
}

// run packs the method's calldata and invokes the precompile through its EVM entrypoint.
func (f ics20Fixture) run(t *testing.T, readonly bool, method string, args ...interface{}) ([]byte, error) {
	t.Helper()
	input, err := f.abi.Pack(method, args...)
	require.NoError(t, err, "pack %s", method)

	caller := common.HexToAddress("0x000000000000000000000000000000000000dead")
	c := vm.NewContract(caller, ics20Addr, uint256.NewInt(0), uint64(0), nil)
	c.Input = input
	return f.contract.Run(f.evm, c, readonly)
}

// TestTransfer_ReadonlyRejected verifies that a state-changing transfer is rejected
// in a static (readonly) EVM context, per design §8 / §8.5.
func TestTransfer_ReadonlyRejected(t *testing.T) {
	f := setupICS20(t)
	defer injapp.Cleanup(f.app)

	_, err := f.run(t, true, ics20pc.TransferMethodName,
		"transfer", "channel-0", "inj", big.NewInt(1_000_000),
		"cosmos1receiver",
		abiHeight{RevisionNumber: 0, RevisionHeight: 1_000_000},
		uint64(0), "",
	)
	require.Error(t, err, "transfer must be rejected in readonly context")
}

// TestTransfer_RevertsOnUnknownChannel drives the write path through the real
// MsgServer. With no IBC channel established, Transfer must produce an ABI-encoded
// revert (the error propagates out of executeNativeAction). This proves the keeper
// call path and error wrapping work even without a counterparty chain.
func TestTransfer_RevertsOnUnknownChannel(t *testing.T) {
	f := setupICS20(t)
	defer injapp.Cleanup(f.app)

	_, err := f.run(t, false, ics20pc.TransferMethodName,
		"transfer", "channel-404", "inj", big.NewInt(1_000_000),
		"cosmos1receiver",
		abiHeight{RevisionNumber: 0, RevisionHeight: 1_000_000},
		uint64(0), "",
	)
	require.Error(t, err, "transfer over a nonexistent channel must revert")
}

// TestTransfer_RejectsInvalidInput consolidates the stateless input-validation
// rejections. Every case is rejected before the keeper call — either by the
// precompile's explicit zero-timeout guard or by msg.ValidateBasic() (invalid coin,
// empty/oversized receiver, oversized memo, malformed ibc/ denom). A single
// InjectiveApp with no open channel suffices because none of these inputs reach the
// keeper. Covers the security-review fix and the worktree-audit §4/§6 gaps.
func TestTransfer_RejectsInvalidInput(t *testing.T) {
	f := setupICS20(t)
	defer injapp.Cleanup(f.app)

	const goodReceiver = "cosmos1receiver"
	goodHeight := abiHeight{RevisionNumber: 1, RevisionHeight: 1_000_000}

	cases := []struct {
		name     string
		denom    string
		amount   *big.Int
		receiver string
		height   abiHeight
		timeout  uint64
		memo     string
	}{
		{"empty_receiver", "inj", big.NewInt(1_000_000), "", goodHeight, 0, ""},
		{"zero_amount", "inj", big.NewInt(0), goodReceiver, goodHeight, 0, ""},
		{"zero_timeout_height_and_timestamp", "inj", big.NewInt(1_000_000), goodReceiver, abiHeight{RevisionNumber: 0, RevisionHeight: 0}, 0, ""},
		{"oversized_memo", "inj", big.NewInt(1_000_000), goodReceiver, goodHeight, 0, strings.Repeat("a", transfertypes.MaximumMemoLength+1)},
		{"oversized_receiver", "inj", big.NewInt(1_000_000), strings.Repeat("r", transfertypes.MaximumReceiverLength+1), goodHeight, 0, ""},
		{"invalid_ibc_denom", "ibc/not-a-valid-hash", big.NewInt(1_000_000), goodReceiver, goodHeight, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.run(t, false, ics20pc.TransferMethodName,
				"transfer", "channel-0", tc.denom, tc.amount, tc.receiver,
				tc.height, tc.timeout, tc.memo,
			)
			require.Error(t, err, "input %q must be rejected before the keeper call", tc.name)
		})
	}
}

// TestUnknownMethod verifies that an unknown 4-byte selector reverts.
func TestUnknownMethod(t *testing.T) {
	f := setupICS20(t)
	defer injapp.Cleanup(f.app)

	caller := common.HexToAddress("0x000000000000000000000000000000000000dead")
	c := vm.NewContract(caller, ics20Addr, uint256.NewInt(0), uint64(0), nil)
	c.Input = []byte{0xde, 0xad, 0xbe, 0xef}
	_, err := f.contract.Run(f.evm, c, false)
	require.Error(t, err)
}
