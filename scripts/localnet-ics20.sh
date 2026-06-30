#!/usr/bin/env bash
# Bring up a standing local ICS20 devnet (2 EVM-enabled injective chains + a
# cosmos relayer + an open transfer channel) and immediately print every piece
# of connection info you need: per-chain cosmos/EVM chain-id, CometBFT RPC,
# gRPC, LCD, EVM JSON-RPC, plus each funded account's bech32 address, EVM (0x)
# address and private key. The same values are written to
# interchaintest/localnet.env so you can `source` them.
#
# The devnet stays up until you press Ctrl+C.
#
# Usage:
#   scripts/localnet-ics20.sh            # build image if missing, then run
#   SKIP_IMAGE_BUILD=1 scripts/localnet-ics20.sh   # never build, fail if missing
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

IMAGE="injectivelabs/injective-core:local"

if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
	if [[ "${SKIP_IMAGE_BUILD:-0}" == "1" ]]; then
		echo "error: $IMAGE not found and SKIP_IMAGE_BUILD=1 set; run 'make image' first." >&2
		exit 1
	fi
	echo ">> $IMAGE not found — building it with 'make image' (this can take a while)..."
	make image
fi

echo ">> Bringing up local ICS20 devnet (2 chains + relayer). ~40s to first block."
echo ">> Endpoints + accounts will be printed below and saved to interchaintest/localnet.env"
echo ">> Press Ctrl+C to tear everything down."
echo

exec make localnet-ics20
