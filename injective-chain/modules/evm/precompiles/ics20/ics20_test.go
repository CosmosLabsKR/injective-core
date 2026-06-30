package ics20

// PURPOSE (Layer 1 — white-box, package ics20):
// Pure in-package unit tests for the precompile's ABI, gas accounting, and argument
// (un)marshaling. These reach unexported symbols (transferArgs, kvGasConfig, ...) and
// never touch a keeper, chain, or StateDB, so they run instantly.
//
// Behavior that needs a live keeper/StateDB is in ics20_keeper_test.go (Layer 2) and
// ics20_integration_test.go (Layer 3, ibctesting), both package ics20_test.

import (
	"math/big"
	"testing"

	storetypes "cosmossdk.io/store/types"
)

// newTestContract builds an ICS20Contract with only the gas config populated. The
// keeper/server are nil; these tests exercise only the ABI, gas, and argument
// marshaling logic, which never touch the keeper.
func newTestContract() *ICS20Contract {
	return &ICS20Contract{kvGasConfig: storetypes.TransientGasConfig()}
}

func TestABILoadsAllMethodsAndEvent(t *testing.T) {
	if _, ok := ics20ABI.Methods[TransferMethodName]; !ok {
		t.Fatalf("ABI missing method %q", TransferMethodName)
	}
	if _, ok := ics20ABI.Events["IBCTransfer"]; !ok {
		t.Fatalf("ABI missing IBCTransfer event")
	}
}

func TestContractMetadata(t *testing.T) {
	c := newTestContract()
	if got := c.Name(); got != "INJ_ICS20" {
		t.Fatalf("Name() = %q, want INJ_ICS20", got)
	}
	want := "0x0000000000000000000000000000000000000068"
	if got := c.Address().Hex(); got != want {
		t.Fatalf("Address() = %s, want %s", got, want)
	}
}

func TestRequiredGas(t *testing.T) {
	c := newTestContract()
	base := func(input []byte) uint64 {
		return uint64(len(input)) * c.kvGasConfig.WriteCostPerByte
	}

	cases := []struct {
		method string
		want   uint64
	}{
		{TransferMethodName, 200_000},
	}
	for _, tc := range cases {
		id := ics20ABI.Methods[tc.method].ID // 4-byte selector
		got := c.RequiredGas(id)
		if want := tc.want + base(id); got != want {
			t.Errorf("RequiredGas(%s) = %d, want %d", tc.method, got, want)
		}
	}

	// short input -> 0
	if got := c.RequiredGas([]byte{0x01}); got != 0 {
		t.Errorf("RequiredGas(short) = %d, want 0", got)
	}
	// unknown selector -> base cost only
	unknown := []byte{0xde, 0xad, 0xbe, 0xef}
	if got := c.RequiredGas(unknown); got != base(unknown) {
		t.Errorf("RequiredGas(unknown) = %d, want %d", got, base(unknown))
	}
}

func TestTransferArgsRoundTrip(t *testing.T) {
	method := ics20ABI.Methods[TransferMethodName]
	in := transferArgs{
		SourcePort:       "transfer",
		SourceChannel:    "channel-0",
		Denom:            "inj",
		Amount:           big.NewInt(1_000_000),
		Receiver:         "cosmos1receiver",
		TimeoutHeight:    solHeight{RevisionNumber: 1, RevisionHeight: 1000},
		TimeoutTimestamp: 1234567890,
		Memo:             "hello",
	}

	packed, err := method.Inputs.Pack(
		in.SourcePort, in.SourceChannel, in.Denom, in.Amount, in.Receiver,
		in.TimeoutHeight, in.TimeoutTimestamp, in.Memo,
	)
	if err != nil {
		t.Fatalf("pack: %v", err)
	}

	values, err := method.Inputs.Unpack(packed)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}

	var out transferArgs
	if err := method.Inputs.Copy(&out, values); err != nil {
		t.Fatalf("copy: %v", err)
	}

	if out.SourcePort != in.SourcePort || out.SourceChannel != in.SourceChannel ||
		out.Denom != in.Denom || out.Amount.Cmp(in.Amount) != 0 ||
		out.Receiver != in.Receiver || out.Memo != in.Memo ||
		out.TimeoutTimestamp != in.TimeoutTimestamp ||
		out.TimeoutHeight != in.TimeoutHeight {
		t.Fatalf("round-trip mismatch:\n in=%+v\nout=%+v", in, out)
	}
}

func TestOutputPacking(t *testing.T) {
	// transfer output: uint64 sequence
	if _, err := ics20ABI.Methods[TransferMethodName].Outputs.Pack(uint64(42)); err != nil {
		t.Fatalf("pack transfer output: %v", err)
	}
}
