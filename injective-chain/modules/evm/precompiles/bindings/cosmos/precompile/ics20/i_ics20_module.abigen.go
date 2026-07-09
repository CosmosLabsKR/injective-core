// Code generated - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.
//
// NOTE: This is an interim, hand-maintained binding for the ICS20 precompile.
// It will be replaced by the abigen-generated output once ICS20.sol lands in
// the InjectiveLabs/solidity-contracts repo and scripts/precompiles-bindings.sh
// is run. The ABI below mirrors IICS20Module in the design document.

package ics20

import (
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
)

// ICS20ModuleMetaData contains all meta data concerning the ICS20Module contract.
var ICS20ModuleMetaData = &bind.MetaData{
	ABI: `[
		{
			"type": "function",
			"name": "transfer",
			"inputs": [
				{ "name": "sourcePort", "type": "string", "internalType": "string" },
				{ "name": "sourceChannel", "type": "string", "internalType": "string" },
				{ "name": "denom", "type": "string", "internalType": "string" },
				{ "name": "amount", "type": "uint256", "internalType": "uint256" },
				{ "name": "receiver", "type": "string", "internalType": "string" },
				{
					"name": "timeoutHeight",
					"type": "tuple",
					"internalType": "struct Height",
					"components": [
						{ "name": "revisionNumber", "type": "uint64", "internalType": "uint64" },
						{ "name": "revisionHeight", "type": "uint64", "internalType": "uint64" }
					]
				},
				{ "name": "timeoutTimestamp", "type": "uint64", "internalType": "uint64" },
				{ "name": "memo", "type": "string", "internalType": "string" }
			],
			"outputs": [
				{ "name": "nextSequence", "type": "uint64", "internalType": "uint64" }
			],
			"stateMutability": "nonpayable"
		},
		{
			"type": "event",
			"name": "IBCTransfer",
			"inputs": [
				{ "name": "sender", "type": "address", "indexed": true, "internalType": "address" },
				{ "name": "receiver", "type": "string", "indexed": false, "internalType": "string" },
				{ "name": "sourcePort", "type": "string", "indexed": false, "internalType": "string" },
				{ "name": "sourceChannel", "type": "string", "indexed": false, "internalType": "string" },
				{ "name": "denom", "type": "string", "indexed": false, "internalType": "string" },
				{ "name": "amount", "type": "uint256", "indexed": false, "internalType": "uint256" },
				{ "name": "memo", "type": "string", "indexed": false, "internalType": "string" }
			],
			"anonymous": false
		}
	]`,
}

// ICS20ModuleABI is the input ABI used to generate the binding from.
// Deprecated: Use ICS20ModuleMetaData.ABI instead.
var ICS20ModuleABI = ICS20ModuleMetaData.ABI
