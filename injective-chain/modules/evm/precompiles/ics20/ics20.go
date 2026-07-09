package ics20

import (
	"errors"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"

	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"

	sdk "github.com/cosmos/cosmos-sdk/types"
	ibctransferkeeper "github.com/cosmos/ibc-go/v8/modules/apps/transfer/keeper"
	ibctransfertypes "github.com/cosmos/ibc-go/v8/modules/apps/transfer/types"

	"github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles"
	"github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles/bindings/cosmos/precompile/ics20"
	"github.com/InjectiveLabs/injective-core/injective-chain/modules/evm/precompiles/types"
	"github.com/InjectiveLabs/metrics/v2"
)

const (
	TransferMethodName = "transfer"
	IBCTransferEvent   = "IBCTransfer"
)

var (
	ics20ABI                 abi.ABI
	ics20ContractAddress     = common.HexToAddress("0x0000000000000000000000000000000000000068")
	ics20GasRequiredByMethod = map[[4]byte]uint64{}
)

var (
	ErrPrecompilePanic = errors.New("precompile panic")
)

func init() {
	if err := ics20ABI.UnmarshalJSON([]byte(ics20.ICS20ModuleMetaData.ABI)); err != nil {
		panic(err)
	}
	for methodName := range ics20ABI.Methods {
		var methodID [4]byte
		copy(methodID[:], ics20ABI.Methods[methodName].ID[:4])
		switch methodName {
		case TransferMethodName:
			ics20GasRequiredByMethod[methodID] = 200_000
		default:
			ics20GasRequiredByMethod[methodID] = 0
		}
	}
}

type Contract struct {
	transferMsgServer ibctransfertypes.MsgServer
	kvGasConfig       storetypes.GasConfig
}

// NewICS20Contract creates the precompiled contract to manage IBC fungible token transfers (ICS-20).
//
// Only the tx method `transfer` is exposed. Denom-trace lookups are intentionally
// omitted: they are read-only and already served by the chain's standard
// gRPC/LCD endpoints (ibc.applications.transfer.v1.Query), so there is no need to
// widen the precompile surface for them.
//
// ibctransferkeeper.Keeper implements ibctransfertypes.MsgServer (Transfer)
// directly via a value receiver, so it can be assigned without a wrapper.
func NewICS20Contract(
	transferKeeper ibctransferkeeper.Keeper,
	kvGasConfig storetypes.GasConfig,
) vm.PrecompiledContract {
	return &Contract{
		transferMsgServer: transferKeeper,
		kvGasConfig:       kvGasConfig,
	}
}

func (*Contract) ABI() abi.ABI {
	return ics20ABI
}

func (*Contract) Address() common.Address {
	return ics20ContractAddress
}

func (*Contract) Name() string {
	return "INJ_ICS20"
}

func (c *Contract) RequiredGas(input []byte) uint64 {
	if len(input) < 4 {
		return 0
	}

	// base cost to prevent large input size
	baseCost := uint64(len(input)) * c.kvGasConfig.WriteCostPerByte
	var methodID [4]byte
	copy(methodID[:], input[:4])
	requiredGas, ok := ics20GasRequiredByMethod[methodID]
	if ok {
		return requiredGas + baseCost
	}
	return baseCost
}

func (c *Contract) Run(evm *vm.EVM, contract *vm.Contract, readonly bool) ([]byte, error) {
	res, err := c.dispatch(evm, contract, readonly)
	if err != nil {
		return types.RevertReasonAndError(err)
	}
	return res, nil
}

func (c *Contract) dispatch(evm *vm.EVM, contract *vm.Contract, readonly bool) (output []byte, err error) {
	stateDB := evm.StateDB.(precompiles.ExtStateDB) //nolint:revive // ok

	defer func() {
		if r := recover(); r != nil {
			// Recover so attacker-crafted input that trips a panic deep in the
			// keeper cannot halt the node. Surface a generic revert to the caller,
			// but log the real cause so operators can diagnose it.
			stateDB.Context().Logger().Error("ics20 precompile panic recovered", "recover", r)
			err = ErrPrecompilePanic
			output = nil
		}
	}()

	// parse input
	methodID := contract.Input[:4]
	method, err := ics20ABI.MethodById(methodID)
	if err != nil {
		return nil, err
	}

	defer func(origCtx sdk.Context) { *stateDB.ContextPtr() = origCtx }(stateDB.Context()) // put back original ctx to remove trace span set on the next line
	defer stateDB.Meter().FuncTiming(stateDB.ContextPtr(), "run", metrics.Tag("svc", "ics20pc"), metrics.Tag("method", method.Name))()

	args, err := method.Inputs.Unpack(contract.Input[4:])
	if err != nil {
		return nil, errors.New("fail to unpack input arguments")
	}

	caller := sdk.AccAddress(contract.Caller().Bytes())

	switch method.Name {
	case TransferMethodName:
		return c.transfer(evm, contract.Caller(), caller, method, args, readonly)
	default:
		return nil, errors.New("unknown method")
	}
}

// transfer's readonly flag is the interface-mandated static-call indicator; a
// state-changing transfer must reject read-only (STATICCALL) execution contexts.
//
//nolint:revive // flag-parameter: readonly is required by the precompile handler contract.
func (c *Contract) transfer(
	evm *vm.EVM,
	callerEVM common.Address,
	caller sdk.AccAddress,
	method *abi.Method,
	args []any,
	readonly bool,
) ([]byte, error) {
	if readonly {
		return nil, errors.New("the method is not readonly")
	}

	var parsed transferArgs
	if err := method.Inputs.Copy(&parsed, args); err != nil {
		return nil, errors.New("fail to unpack input arguments")
	}

	timeoutHeight := toClientHeight(parsed.TimeoutHeight)

	// Reject a transfer with neither a timeout height nor a timeout timestamp.
	// ibc-go's MsgTransfer.ValidateBasic does not check this, and the channel
	// keeper then sends a packet that can never time out, so funds escrowed for a
	// packet that is never relayed would be locked with no timeout-refund path.
	if timeoutHeight.IsZero() && parsed.TimeoutTimestamp == 0 {
		return nil, errors.New("timeout height and timeout timestamp cannot both be zero")
	}

	// Build the coin with a struct literal (not sdk.NewCoin) so a malformed denom
	// or bad amount surfaces as a clean ValidateBasic error instead of a panic.
	// Sender is always derived from the caller; it can never be spoofed via an argument.
	msg := &ibctransfertypes.MsgTransfer{
		SourcePort:       parsed.SourcePort,
		SourceChannel:    parsed.SourceChannel,
		Token:            sdk.Coin{Denom: parsed.Denom, Amount: sdkmath.NewIntFromBigInt(parsed.Amount)},
		Sender:           caller.String(),
		Receiver:         parsed.Receiver,
		TimeoutHeight:    timeoutHeight,
		TimeoutTimestamp: parsed.TimeoutTimestamp,
		Memo:             parsed.Memo,
	}

	// Stateless validation (port/channel ids, positive coin, valid denom, receiver
	// length, memo length, ...) — matches the bank/exchange precompiles which also
	// call ValidateBasic before invoking the keeper MsgServer.
	if err := msg.ValidateBasic(); err != nil {
		return nil, err
	}

	// NOTE: the keeper MsgServer is invoked directly rather than through the
	// MsgServiceRouter, so router-level policy (e.g. an x/circuit breaker) does NOT
	// apply to this precompile path. This is consistent with the bank/exchange/
	// staking precompiles, and the app currently wires no x/circuit module, so there
	// is no breaker to honor today. If x/circuit is added later, route this through
	// the MsgServiceRouter (or add an sdk.MsgTypeURL allow check) to subject
	// precompile-originated transfers to the same policy.
	var resp *ibctransfertypes.MsgTransferResponse
	err := c.executeNativeAction(evm, func(ctx sdk.Context) (err error) {
		resp, err = c.transferMsgServer.Transfer(ctx, msg)
		return err
	})
	if err != nil {
		return nil, err
	}

	// Emit the IBCTransfer ABI event as an EVM log so Solidity callers and indexers
	// can observe the transfer. The log is journaled by the StateDB, so it is
	// reverted automatically if the surrounding message call reverts.
	if err := c.emitIBCTransferEvent(evm, callerEVM, msg); err != nil {
		return nil, err
	}

	return method.Outputs.Pack(resp.Sequence)
}

// emitIBCTransferEvent adds the `IBCTransfer` ABI event as an EVM log. The
// underlying cosmos IBC events (send_packet, transfer) are still emitted and
// committed by the StateDB inside executeNativeAction; this surfaces an
// EVM-native log for EVM-side consumers.
func (c *Contract) emitIBCTransferEvent(evm *vm.EVM, sender common.Address, msg *ibctransfertypes.MsgTransfer) error {
	event := ics20ABI.Events[IBCTransferEvent]

	// Non-indexed args, packed in ABI declaration order, become the log data.
	data, err := event.Inputs.NonIndexed().Pack(
		msg.Receiver,
		msg.SourcePort,
		msg.SourceChannel,
		msg.Token.Denom,
		msg.Token.Amount.BigInt(),
		msg.Memo,
	)
	if err != nil {
		return err
	}

	stateDB := evm.StateDB.(precompiles.ExtStateDB) //nolint:revive // ok
	stateDB.AddLog(&ethtypes.Log{
		Address: c.Address(),
		Topics: []common.Hash{
			event.ID,                           // topic[0]: event signature hash
			common.BytesToHash(sender.Bytes()), // topic[1]: indexed sender (left-padded)
		},
		Data:        data,
		BlockNumber: evm.Context.BlockNumber.Uint64(),
	})
	return nil
}

func (c *Contract) executeNativeAction(evm *vm.EVM, action func(ctx sdk.Context) error) error {
	stateDB := evm.StateDB.(precompiles.ExtStateDB) //nolint:revive // ok
	// A nil EventConverter is passed: the underlying cosmos IBC events (send_packet,
	// transfer) are emitted and committed via the StateDB but are not converted to
	// EVM logs here. The ABI `IBCTransfer` event is instead emitted explicitly as an
	// EVM log in transfer() (see emitIBCTransferEvent) after a successful transfer.
	return stateDB.ExecuteNativeAction(
		c.Address(),
		nil,
		action,
	)
}
