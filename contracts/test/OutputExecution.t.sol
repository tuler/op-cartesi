// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.22;

import {Test} from "forge-std/Test.sol";

import {OutputValidityProof} from "cartesi-rollups-contracts/src/common/OutputValidityProof.sol";
import {Outputs} from "cartesi-rollups-contracts/src/common/Outputs.sol";

import {OutputTree} from "./OutputTree.sol";
import {PasserTrieFixture} from "./PasserTrie.sol";

import {
    OPOutputsMerkleRootValidator, OutputRootProof
} from "../src/OPOutputsMerkleRootValidator.sol";
import {
    IAnchorStateRegistry, IDisputeGame, IDisputeGameFactory, IOptimismPortal
} from "../src/interfaces/IDisputeGame.sol";
import {OutputExecutor} from "../src/OutputExecutor.sol";

/// @notice A dispute game with settable fields, standing in for OP's.
contract MockGame {
    uint256 internal immutable chainId;
    bytes32 internal immutable outputRoot;
    uint256 public l2SequenceNumber;
    uint8 public status;
    uint64 public createdAt;

    error UnknownChainId();

    constructor(uint256 chainId_, bytes32 outputRoot_, uint256 l2SequenceNumber_, uint8 status_) {
        chainId = chainId_;
        outputRoot = outputRoot_;
        l2SequenceNumber = l2SequenceNumber_;
        status = status_;
        createdAt = uint64(block.timestamp);
    }

    function setStatus(uint8 status_) external {
        status = status_;
    }

    /// @dev Reverts for a chain the super root does not cover, as OP's does.
    function rootClaimByChainId(uint256 chainId_) external view returns (bytes32) {
        if (chainId_ != chainId) revert UnknownChainId();
        return outputRoot;
    }
}

contract MockFactory {
    uint32 public immutable gameType;
    address[] public games;

    constructor(uint32 gameType_) {
        gameType = gameType_;
    }

    function add(address game) external returns (uint256) {
        games.push(game);
        return games.length - 1;
    }

    function gameAtIndex(uint256 i) external view returns (uint32, uint64, IDisputeGame) {
        return (gameType, 0, IDisputeGame(games[i]));
    }

    function gameCount() external view returns (uint256) {
        return games.length;
    }
}

/// @notice The guardian's controls, as OP's AnchorStateRegistry answers for them.
contract MockRegistry is IAnchorStateRegistry {
    mapping(IDisputeGame => bool) public blacklisted;
    mapping(IDisputeGame => bool) public unrespected;
    uint64 public retirementTimestamp;
    bool public paused;

    function blacklist(IDisputeGame game) external {
        blacklisted[game] = true;
    }

    function disrespect(IDisputeGame game) external {
        unrespected[game] = true;
    }

    function retireAll() external {
        retirementTimestamp = uint64(block.timestamp);
    }

    function setPaused(bool paused_) external {
        paused = paused_;
    }

    function isGameProper(IDisputeGame game) external view returns (bool) {
        return !blacklisted[game] && game.createdAt() > retirementTimestamp && !paused;
    }

    function isGameRespected(IDisputeGame game) external view returns (bool) {
        return !unrespected[game];
    }
}

contract MockPortal {
    IAnchorStateRegistry public anchorStateRegistry;

    constructor(IAnchorStateRegistry registry) {
        anchorStateRegistry = registry;
    }

    function migrate(IAnchorStateRegistry registry) external {
        anchorStateRegistry = registry;
    }
}

contract Recipient {
    uint256 public received;

    receive() external payable {
        received += msg.value;
    }
}

contract OutputExecutionTest is Test {
    using OutputTree for bytes32[];

    uint32 constant GAME_TYPE = 5;
    uint256 constant L2_CHAIN_ID = 901;
    uint8 constant IN_PROGRESS = 0;
    uint8 constant CHALLENGER_WINS = 1;
    uint8 constant DEFENDER_WINS = 2;

    MockFactory factory;
    MockRegistry registry;
    MockPortal portal;
    OPOutputsMerkleRootValidator validator;
    OutputExecutor executor;

    bytes32[] leaves;

    function setUp() public {
        factory = new MockFactory(GAME_TYPE);
        registry = new MockRegistry();
        portal = new MockPortal(registry);
        address predicted = vm.computeCreateAddress(address(this), vm.getNonce(address(this)) + 1);
        validator = new OPOutputsMerkleRootValidator(
            IDisputeGameFactory(address(factory)),
            IOptimismPortal(address(portal)),
            GAME_TYPE,
            L2_CHAIN_ID,
            predicted,
            0,
            false
        );
        executor = new OutputExecutor(validator);
        assertEq(address(executor), predicted, "executor did not land where the validator expects");
        vm.deal(address(executor), 100 ether);
    }

    /// @dev Appends an output to the chain-wide tree and returns its index.
    function appendOutput(bytes memory output) internal returns (uint256) {
        leaves.push(keccak256(output));
        return leaves.length - 1;
    }

    function outputsRoot() internal view returns (bytes32) {
        return leaves.root();
    }

    function proofFor(uint256 index) internal view returns (OutputValidityProof memory) {
        return OutputValidityProof({
            outputIndex: uint64(index),
            outputHashesSiblings: leaves.siblings(index)
        });
    }

    /// @dev Builds the OP output root the way op-node does, and proposes it.
    /// The messagePasserStorageRoot is the withdrawal trie's root — here the
    /// single-slot trie holding the outputs root, which is exactly what the
    /// chain commits for a block with no OP withdrawals — and the storage
    /// proof of that slot is what accept() takes alongside the preimage.
    function propose(uint256 l2Block, uint8 status)
        internal
        returns (uint256, OutputRootProof memory, bytes[] memory)
    {
        return proposeFor(L2_CHAIN_ID, l2Block, status);
    }

    function proposeFor(uint256 chainId, uint256 l2Block, uint8 status)
        internal
        returns (uint256, OutputRootProof memory, bytes[] memory)
    {
        (bytes32 trieRoot, bytes[] memory slotProof) = PasserTrieFixture.outputsOnlyTrie(outputsRoot());
        OutputRootProof memory proof = OutputRootProof({
            version: bytes32(0),
            stateRoot: keccak256(abi.encode("machine root", l2Block)),
            messagePasserStorageRoot: trieRoot,
            latestBlockhash: keccak256(abi.encode("block hash", l2Block))
        });
        bytes32 claim = keccak256(
            abi.encode(
                proof.version, proof.stateRoot, proof.messagePasserStorageRoot, proof.latestBlockhash
            )
        );
        MockGame game = new MockGame(chainId, claim, l2Block, status);
        return (factory.add(address(game)), proof, slotProof);
    }

    function voucher(address destination, uint256 value) internal pure returns (bytes memory) {
        return abi.encodeCall(Outputs.Voucher, (destination, value, ""));
    }

    /// The path the whole design exists for: a voucher the machine emitted is
    /// proven against a proposal made by stock op-proposer, and executed.
    function testVoucherExecutesAgainstAProposal() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);

        validator.accept(gameIndex, proof, slotProof);
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));

        assertEq(alice.received(), 1 ether, "the voucher did not pay out");
        assertTrue(executor.executed(index), "the output was not marked executed");
    }

    /// A voucher is a single-use permission.
    function testVoucherCannotBeReplayed() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);
        validator.accept(gameIndex, proof, slotProof);

        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
        vm.expectRevert(abi.encodeWithSelector(OutputExecutor.OutputAlreadyExecuted.selector, index));
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
    }

    /// An output the machine never emitted has no proof, so nothing it is
    /// paired with reproduces an accepted root.
    function testForgedOutputIsRejected() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);
        validator.accept(gameIndex, proof, slotProof);

        bytes memory forged = voucher(address(alice), 99 ether);
        vm.expectRevert();
        executor.executeOutput(forged, proofFor(index));
    }

    /// Nothing executes until a proposal has been opened on L1.
    function testNothingExecutesWithoutAnAcceptedProposal() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        propose(100, IN_PROGRESS);
        vm.expectRevert();
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
    }

    /// The claim is what binds an outputs root to L1; a proof that does not
    /// hash to it proves nothing.
    function testAcceptRejectsAProofThatDoesNotOpenTheClaim() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);
        proof.messagePasserStorageRoot = keccak256("a different outputs root");
        vm.expectRevert();
        validator.accept(gameIndex, proof, slotProof);
    }

    /// A super root covers a set of chains, and only this chain's output root in
    /// it says anything about this chain's outputs.
    function testAcceptRejectsAProposalForAnotherChain() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) =
            proposeFor(L2_CHAIN_ID + 1, 100, DEFENDER_WINS);
        vm.expectRevert(MockGame.UnknownChainId.selector);
        validator.accept(gameIndex, proof, slotProof);
    }

    /// A challenged game is never a source of truth, whatever the posture.
    function testAcceptRejectsAChallengedGame() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, CHALLENGER_WINS);
        vm.expectRevert(OPOutputsMerkleRootValidator.GameChallenged.selector);
        validator.accept(gameIndex, proof, slotProof);
    }

    /// The strict posture a chain with a real proof system sets.
    function testResolvedOnlyValidatorWaitsForTheDefenderToWin() public {
        OPOutputsMerkleRootValidator strict = new OPOutputsMerkleRootValidator(
            IDisputeGameFactory(address(factory)),
            IOptimismPortal(address(portal)),
            GAME_TYPE,
            L2_CHAIN_ID,
            address(executor),
            1 days,
            true
        );
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 unresolved, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);
        vm.expectRevert(
            abi.encodeWithSelector(OPOutputsMerkleRootValidator.GameNotResolved.selector, IN_PROGRESS)
        );
        strict.accept(unresolved, proof, slotProof);

        (uint256 resolved, OutputRootProof memory proof2, bytes[] memory slotProof2) = propose(101, DEFENDER_WINS);
        vm.expectRevert(); // still inside the maturity delay
        strict.accept(resolved, proof2, slotProof2);

        vm.warp(block.timestamp + 1 days);
        strict.accept(resolved, proof2, slotProof2);
        assertTrue(strict.isOutputsMerkleRootValid(address(executor), outputsRoot()));
    }

    /// The interface's other question, answered from the same preimage.
    function testMachineRootTracksTheHighestProposal() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 first, OutputRootProof memory p1, bytes[] memory sp1) = propose(100, IN_PROGRESS);
        validator.accept(first, p1, sp1);
        assertEq(validator.getLastFinalizedMachineMerkleRoot(address(executor)), p1.stateRoot);

        appendOutput(voucher(address(0xbeef), 2 ether));
        (uint256 second, OutputRootProof memory p2, bytes[] memory sp2) = propose(200, IN_PROGRESS);
        validator.accept(second, p2, sp2);
        assertEq(validator.getLastFinalizedMachineMerkleRoot(address(executor)), p2.stateRoot);

        // An older proposal must not move it backwards.
        validator.accept(first, p1, sp1);
        assertEq(validator.getLastFinalizedMachineMerkleRoot(address(executor)), p2.stateRoot);
    }

    /// One validator answers for one application.
    function testValidatorAnswersOnlyForItsApplication() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);
        validator.accept(gameIndex, proof, slotProof);
        assertTrue(validator.isOutputsMerkleRootValid(address(executor), outputsRoot()));
        assertFalse(validator.isOutputsMerkleRootValid(address(0xdead), outputsRoot()));
    }

    /// The tree is cumulative, so an old output stays provable against a later
    /// proposal — which is what a user actually has to prove against.
    function testOldOutputProvesAgainstALaterProposal() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        propose(100, IN_PROGRESS); // never accepted

        for (uint256 i; i < 5; ++i) {
            appendOutput(voucher(address(0xbeef), i));
        }
        (uint256 later, OutputRootProof memory proof, bytes[] memory slotProof) = propose(200, IN_PROGRESS);
        validator.accept(later, proof, slotProof);

        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
        assertEq(alice.received(), 1 ether);
    }

    function gameAt(uint256 gameIndex) internal view returns (IDisputeGame) {
        return IDisputeGame(factory.games(gameIndex));
    }

    function expectBlocked(uint256 gameIndex) internal {
        vm.expectRevert(
            abi.encodeWithSelector(OPOutputsMerkleRootValidator.GameBlocked.selector, gameAt(gameIndex))
        );
    }

    function expectRootNotValid() internal {
        vm.expectRevert(
            abi.encodeWithSelector(OutputExecutor.OutputsMerkleRootNotValid.selector, outputsRoot())
        );
    }

    /// A proposal the guardian has blocked cannot be opened, by any of the ways
    /// the guardian has of blocking one.
    function testAcceptRejectsABlacklistedGame() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, DEFENDER_WINS);
        registry.blacklist(gameAt(gameIndex));
        expectBlocked(gameIndex);
        validator.accept(gameIndex, proof, slotProof);
    }

    function testAcceptRejectsARetiredGame() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, DEFENDER_WINS);
        registry.retireAll();
        expectBlocked(gameIndex);
        validator.accept(gameIndex, proof, slotProof);
    }

    function testAcceptRejectsAGameThatWasNotRespected() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, DEFENDER_WINS);
        registry.disrespect(gameAt(gameIndex));
        expectBlocked(gameIndex);
        validator.accept(gameIndex, proof, slotProof);
    }

    /// Accepting a proposal is permissionless and immediate, so the guardian
    /// will usually act after it. The voucher must still not pay.
    function testVoucherDoesNotExecuteOnceItsProposalIsBlacklisted() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, DEFENDER_WINS);
        validator.accept(gameIndex, proof, slotProof);

        registry.blacklist(gameAt(gameIndex));

        assertEq(validator.getLastFinalizedMachineMerkleRoot(address(executor)), bytes32(0));
        expectRootNotValid();
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
        assertEq(alice.received(), 0);
    }

    /// A game accepted while in progress can still be lost.
    function testVoucherDoesNotExecuteOnceItsProposalLoses() public {
        uint256 index = appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, IN_PROGRESS);
        validator.accept(gameIndex, proof, slotProof);

        MockGame(address(gameAt(gameIndex))).setStatus(CHALLENGER_WINS);

        expectRootNotValid();
        executor.executeOutput(voucher(address(0xbeef), 1 ether), proofFor(index));
    }

    /// Blocking a proposal does not strand the outputs in it: a good proposal
    /// restores them, even one for an earlier block than the blocked one.
    function testAnotherProposalReplacesABlockedOne() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        (uint256 good, OutputRootProof memory goodProof, bytes[] memory goodSlot) = propose(100, DEFENDER_WINS);
        (uint256 bad, OutputRootProof memory badProof, bytes[] memory badSlot) = propose(200, DEFENDER_WINS);
        validator.accept(bad, badProof, badSlot);
        registry.blacklist(gameAt(bad));

        validator.accept(good, goodProof, goodSlot);

        assertEq(validator.getLastFinalizedMachineMerkleRoot(address(executor)), goodProof.stateRoot);
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
        assertEq(alice.received(), 1 ether);
    }

    /// A pause stops vouchers while it lasts, and accepted proposals count again
    /// afterwards without being accepted again.
    function testPauseStopsVouchersUntilItIsLifted() public {
        Recipient alice = new Recipient();
        uint256 index = appendOutput(voucher(address(alice), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, DEFENDER_WINS);
        validator.accept(gameIndex, proof, slotProof);

        registry.setPaused(true);
        expectBlocked(gameIndex);
        validator.accept(gameIndex, proof, slotProof);
        expectRootNotValid();
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));

        registry.setPaused(false);
        executor.executeOutput(voucher(address(alice), 1 ether), proofFor(index));
        assertEq(alice.received(), 1 ether);
    }

    /// An OP upgrade can move the portal to a new registry, and the guardian
    /// acts on whichever one the portal uses.
    function testValidatorFollowsThePortalToANewRegistry() public {
        appendOutput(voucher(address(0xbeef), 1 ether));
        (uint256 gameIndex, OutputRootProof memory proof, bytes[] memory slotProof) = propose(100, DEFENDER_WINS);
        validator.accept(gameIndex, proof, slotProof);

        MockRegistry next = new MockRegistry();
        portal.migrate(next);
        assertTrue(validator.isOutputsMerkleRootValid(address(executor), outputsRoot()));
        next.blacklist(gameAt(gameIndex));
        assertFalse(validator.isOutputsMerkleRootValid(address(executor), outputsRoot()));
    }
}
