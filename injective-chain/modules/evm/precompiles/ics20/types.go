package ics20

import (
	"math/big"

	clienttypes "github.com/cosmos/ibc-go/v8/modules/core/02-client/types"
)

// solHeight mirrors the Solidity `Height` tuple (IBC client height).
type solHeight struct {
	RevisionNumber uint64
	RevisionHeight uint64
}

// transferArgs mirrors the full input tuple list of `transfer(...)`, used with
// abi.Arguments.Copy to decode nested tuples (timeoutHeight) safely.
type transferArgs struct {
	SourcePort       string
	SourceChannel    string
	Denom            string
	Amount           *big.Int
	Receiver         string
	TimeoutHeight    solHeight
	TimeoutTimestamp uint64
	Memo             string
}

func toClientHeight(h solHeight) clienttypes.Height {
	return clienttypes.Height{
		RevisionNumber: h.RevisionNumber,
		RevisionHeight: h.RevisionHeight,
	}
}
