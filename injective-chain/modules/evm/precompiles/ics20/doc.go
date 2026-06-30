// Package ics20 provides the ICS20 (IBC fungible token transfer) EVM precompile.
// The precompile is deployed at address 0x0000000000000000000000000000000000000068
// and lets EVM smart contracts initiate IBC transfers.
//
// It exposes a single state-mutating method, transfer, which wraps the
// x/ibc-transfer MsgServer. The sender is always derived from the caller, never
// from an argument. Denom-trace lookups are intentionally not exposed; they are
// served by the chain's standard gRPC/LCD endpoints.
package ics20
