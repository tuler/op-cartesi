// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.22;

/// @notice The subset of OP's dispute game interface this contract reads.
interface IDisputeGame {
    /// @notice The output root the game claims for one chain. In a super root
    /// game `rootClaim` is a hash over the output roots of several chains.
    function rootClaimByChainId(uint256 chainId) external pure returns (bytes32);
    /// @notice What the proposal is as of: an L2 timestamp in a super root
    /// game, an L2 block number in the others.
    function l2SequenceNumber() external pure returns (uint256);
    function status() external view returns (uint8);
    function createdAt() external pure returns (uint64);
}

interface IDisputeGameFactory {
    function gameAtIndex(uint256 index)
        external
        view
        returns (uint32 gameType, uint64 timestamp, IDisputeGame proxy);
    function gameCount() external view returns (uint256);
}

/// @notice OP's record of which proposals still stand. The guardian blocks one
/// by blacklisting its game, a whole set by retiring every game created so far,
/// and all of them for a while by pausing.
interface IAnchorStateRegistry {
    /// @notice False for a game that the factory did not create, or that is
    /// blacklisted or retired, and for every game while the system is paused.
    function isGameProper(IDisputeGame game) external view returns (bool);
    /// @notice Whether the game's type was the respected one at its creation.
    function isGameRespected(IDisputeGame game) external view returns (bool);
}

interface IOptimismPortal {
    function anchorStateRegistry() external view returns (IAnchorStateRegistry);
}
