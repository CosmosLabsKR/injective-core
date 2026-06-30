// SPDX-License-Identifier: UNLICENSED
pragma solidity ^0.8.27;

struct Height { uint64 revisionNumber; uint64 revisionHeight; }
struct PageRequest { bytes key; uint64 offset; uint64 limit; bool countTotal; bool reverse; }
struct PageResponse { bytes nextKey; uint64 total; }
struct DenomTrace { string path; string baseDenom; }

interface IICS20Module {
    function transfer(
        string calldata sourcePort, string calldata sourceChannel,
        string calldata denom, uint256 amount, string calldata receiver,
        Height calldata timeoutHeight, uint64 timeoutTimestamp, string calldata memo
    ) external returns (uint64 nextSequence);
    function denomTrace(string calldata hash) external view returns (DenomTrace memory trace);
    function denomTraces(PageRequest calldata pageRequest)
        external view returns (DenomTrace[] memory traces, PageResponse memory pageResponse);
    function denomHash(string calldata trace) external view returns (string memory hash);
}

/// @dev Thin on-chain caller used to prove the deployed-bytecode -> CALL -> precompile path.
contract ICS20Caller {
    address constant ICS20_PRECOMPILE = 0x0000000000000000000000000000000000000068;
    IICS20Module constant ICS20 = IICS20Module(ICS20_PRECOMPILE);

    function traceByHash(string calldata hash)
        external view returns (string memory path, string memory baseDenom)
    {
        DenomTrace memory t = ICS20.denomTrace(hash);
        return (t.path, t.baseDenom);
    }

    function hashByPath(string calldata fullPath) external view returns (string memory) {
        return ICS20.denomHash(fullPath);
    }

    function countTraces() external view returns (uint256) {
        PageRequest memory p = PageRequest(bytes(""), 0, 100, false, false);
        (DenomTrace[] memory traces, ) = ICS20.denomTraces(p);
        return traces.length;
    }

    function doTransfer(
        string calldata port, string calldata channel, string calldata denom,
        uint256 amount, string calldata receiver,
        uint64 revisionNumber, uint64 revisionHeight, uint64 timeoutTs, string calldata memo
    ) external returns (uint64) {
        return ICS20.transfer(port, channel, denom, amount, receiver,
            Height(revisionNumber, revisionHeight), timeoutTs, memo);
    }
}
