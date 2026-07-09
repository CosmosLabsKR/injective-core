// SPDX-License-Identifier: UNLICENSED
pragma solidity ^0.8.27;

struct Height { uint64 revisionNumber; uint64 revisionHeight; }

interface IICS20Module {
    function transfer(
        string calldata sourcePort, string calldata sourceChannel,
        string calldata denom, uint256 amount, string calldata receiver,
        Height calldata timeoutHeight, uint64 timeoutTimestamp, string calldata memo
    ) external returns (uint64 nextSequence);
}

/// @dev Thin on-chain caller used to prove the deployed-bytecode -> CALL -> precompile path.
/// Only the write (transfer) path is exposed, matching the precompile surface: denom-trace
/// queries are intentionally not part of the precompile (served by gRPC/LCD instead).
contract ICS20Caller {
    address constant ICS20_PRECOMPILE = 0x0000000000000000000000000000000000000068;
    IICS20Module constant ICS20 = IICS20Module(ICS20_PRECOMPILE);

    function doTransfer(
        string calldata port, string calldata channel, string calldata denom,
        uint256 amount, string calldata receiver,
        uint64 revisionNumber, uint64 revisionHeight, uint64 timeoutTs, string calldata memo
    ) external returns (uint64) {
        return ICS20.transfer(port, channel, denom, amount, receiver,
            Height(revisionNumber, revisionHeight), timeoutTs, memo);
    }
}
