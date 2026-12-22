// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.22;

import {IOutputsMerkleRootValidator} from "cartesi-rollups-contracts/src/consensus/IOutputsMerkleRootValidator.sol";
import {IERC165} from "@openzeppelin-contracts-5.2.0/utils/introspection/IERC165.sol";

import {IAnchorStateRegistry, IDisputeGame, IDisputeGameFactory, IOptimismPortal} from "./interfaces/IDisputeGame.sol";
import {SecureMerkleTrie} from "./vendor/optimism/SecureMerkleTrie.sol";
import {RLPReader} from "./vendor/optimism/RLPReader.sol";

/// @notice OP's OutputRootProof, the preimage of the output root a proposal
/// records on L1. Verbatim from the OP Stack's Types.sol, because the hash has
/// to match what op-node computed.
struct OutputRootProof {
    bytes32 version;
    bytes32 stateRoot;
    bytes32 messagePasserStorageRoot;
    bytes32 latestBlockhash;
}

/// @title OPOutputsMerkleRootValidator
/// @notice Lets Cartesi's output execution verify against proposals the OP
/// Stack already makes.
///
/// This is the whole bridge between the two settlement models, and it is small
/// for a reason. A Cartesi `Application` asks one question before executing a
/// voucher — `isOutputsMerkleRootValid` — and an OP proposal already commits to
/// the answer: it claims an output root for this chain, which op-node builds as
///
///     keccak256(version ‖ stateRoot ‖ messagePasserStorageRoot ‖ blockHash)
///
/// and on this chain `messagePasserStorageRoot` is the header's
/// `withdrawalsRoot` — the message passer storage trie the guest maintains.
/// The Cartesi outputs Merkle root sits in that trie at a reserved slot
/// (`keccak256("op-cartesi.outputsMerkleRoot")`), so opening a claim takes the
/// preimage's four words plus one storage proof — verified by the *same*
/// `SecureMerkleTrie` code `OptimismPortal.proveWithdrawalTransaction` runs
/// against the same root, vendored rather than reimplemented. That turns a
/// proposal made by stock `op-proposer` into an outputs root that stock
/// `Application.executeOutput` will accept.
///
/// Nothing here changes `OptimismPortal`. Since the withdrawal trie is a
/// genuine Ethereum storage trie, the portal's own withdrawal path works
/// unmodified for OP `Withdrawal` messages the guest emits; this contract
/// exists for the outputs the portal cannot execute — Cartesi vouchers and
/// notices, ERC-20 withdrawals among them — which verify against the outputs
/// root this contract records.
///
/// A proposal the guardian blocks stops counting here as it does there. The
/// portal asks OP's `AnchorStateRegistry` whether a game still stands, and this
/// contract asks the same registry the same questions, both when a proposal is
/// accepted and every time an output is executed against it.
contract OPOutputsMerkleRootValidator is IOutputsMerkleRootValidator {
    /// @notice The reserved slot of the withdrawal trie that holds the Cartesi
    /// outputs Merkle root — the hash of a name rather than a small integer,
    /// so it cannot collide with a sentMessages slot (those hash a 64-byte
    /// mapping preimage) without a keccak collision.
    bytes32 internal constant OUTPUTS_ROOT_SLOT = keccak256("op-cartesi.outputsMerkleRoot");

    /// @notice Game status values from OP's GameStatus enum.
    uint8 internal constant IN_PROGRESS = 0;
    uint8 internal constant CHALLENGER_WINS = 1;
    uint8 internal constant DEFENDER_WINS = 2;

    IDisputeGameFactory public immutable factory;
    /// @notice The portal whose registry decides which proposals still stand.
    ///
    /// The portal rather than the registry itself, because an OP upgrade can
    /// move the portal to a new registry. The guardian then acts on the new
    /// one, and a validator holding the old address would never hear of it.
    IOptimismPortal public immutable portal;
    /// @notice Only games of this type are read. A chain that later registers a
    /// Cartesi-native game type points a new validator at it.
    uint32 public immutable gameType;
    /// @notice The L2 chain whose output root is read out of a proposal.
    uint256 public immutable l2ChainId;
    /// @notice The application whose outputs these are. One validator serves
    /// one application, which is what makes the appContract argument of
    /// isOutputsMerkleRootValid answerable.
    address public immutable appContract;
    /// @notice How long a proposal must have stood before its outputs count.
    uint256 public immutable maturityDelay;
    /// @notice Whether a game must have resolved in the defender's favour.
    ///
    /// False is the permissioned posture: proposals are made by an authorised
    /// proposer and nothing can dispute them, because no fault proof VM can
    /// execute a Cartesi Machine yet. It is the same trust assumption the chain
    /// already runs under, made explicit in a constructor argument rather than
    /// hidden. True is what a chain with a real proof system sets, and then
    /// maturityDelay should cover the dispute window.
    ///
    /// It adds nothing for OP's super permissioned game (type 5), which is
    /// created already resolved for the defender.
    bool public immutable requireDefenderWins;

    /// @notice The proposal each outputs root is accepted on the strength of:
    /// the highest one it was seen at, among those that still stand.
    ///
    /// The game is kept, not only the fact of acceptance, because the guardian
    /// can block a proposal after it was accepted.
    mapping(bytes32 => IDisputeGame) public acceptedGame;
    /// @notice The highest proposal accepted so far, among those that still
    /// stand, and the machine root it commits to.
    ///
    /// This costs nothing to keep: OP's output root already commits to the
    /// machine's Merkle root in the same preimage as the outputs root, so
    /// opening a claim yields both of the fields Cartesi's interface asks for.
    IDisputeGame internal lastFinalizedGame;
    bytes32 internal lastFinalizedMachineRoot;

    event OutputsMerkleRootAccepted(
        bytes32 indexed outputsMerkleRoot, uint256 indexed gameIndex, uint256 l2SequenceNumber
    );

    error WrongGameType(uint32 got, uint32 want);
    error GameNotResolved(uint8 status);
    error GameChallenged();
    error GameBlocked(IDisputeGame game);
    error GameTooYoung(uint64 createdAt, uint256 maturesAt);
    error ProofDoesNotMatchClaim(bytes32 computed, bytes32 claimed);
    error OutputsRootValueTooLong(uint256 length);

    constructor(
        IDisputeGameFactory factory_,
        IOptimismPortal portal_,
        uint32 gameType_,
        uint256 l2ChainId_,
        address appContract_,
        uint256 maturityDelay_,
        bool requireDefenderWins_
    ) {
        factory = factory_;
        portal = portal_;
        gameType = gameType_;
        l2ChainId = l2ChainId_;
        appContract = appContract_;
        maturityDelay = maturityDelay_;
        requireDefenderWins = requireDefenderWins_;
    }

    /// @notice Open a proposal's root claim and record the Cartesi outputs root
    /// it commits to.
    ///
    /// Permissionless by design: both proofs are checked against a claim
    /// already on L1, so anyone submitting them can only make true statements.
    /// Whoever wants to execute an output calls this once for the proposal
    /// they intend to prove against. If the guardian later blocks that proposal,
    /// calling this again with one that stands makes the output executable.
    ///
    /// @param outputsRootProof The storage proof of OUTPUTS_ROOT_SLOT against
    /// the proposal's messagePasserStorageRoot: the RLP trie nodes
    /// eth_getProof (or cartesi_getOutputProof) serves for that slot.
    function accept(uint256 gameIndex, OutputRootProof calldata proof, bytes[] calldata outputsRootProof)
        external
    {
        (uint32 gt,, IDisputeGame game) = factory.gameAtIndex(gameIndex);
        if (gt != gameType) revert WrongGameType(gt, gameType);

        uint8 status = game.status();
        if (status == CHALLENGER_WINS) revert GameChallenged();
        if (requireDefenderWins && status != DEFENDER_WINS) revert GameNotResolved(status);
        if (_isBlocked(game)) revert GameBlocked(game);

        uint64 createdAt = game.createdAt();
        if (block.timestamp < uint256(createdAt) + maturityDelay) {
            revert GameTooYoung(createdAt, uint256(createdAt) + maturityDelay);
        }

        bytes32 computed = keccak256(
            abi.encode(
                proof.version, proof.stateRoot, proof.messagePasserStorageRoot, proof.latestBlockhash
            )
        );
        bytes32 claimed = game.rootClaimByChainId(l2ChainId);
        if (computed != claimed) revert ProofDoesNotMatchClaim(computed, claimed);

        // The withdrawalsRoot is the message passer trie; the outputs root
        // is the value its reserved slot holds. The same verifier the portal
        // uses opens it, so the two consumers of the trie cannot drift.
        bytes32 outputsMerkleRoot = _readOutputsRoot(proof.messagePasserStorageRoot, outputsRootProof);

        // The outputs tree is cumulative over the chain, so a later proposal
        // establishes a superset of what an earlier one did. Keeping the
        // highest proposal an outputs root was seen at makes that visible without
        // changing the answer. A blocked proposal gives way to any that stands.
        uint256 l2SequenceNumber = game.l2SequenceNumber();
        if (_supersedes(l2SequenceNumber, acceptedGame[outputsMerkleRoot])) {
            acceptedGame[outputsMerkleRoot] = game;
        }
        if (_supersedes(l2SequenceNumber, lastFinalizedGame)) {
            lastFinalizedGame = game;
            lastFinalizedMachineRoot = proof.stateRoot;
        }
        emit OutputsMerkleRootAccepted(outputsMerkleRoot, gameIndex, l2SequenceNumber);
    }

    /// @notice Whether the guardian has blocked a proposal, by the two checks
    /// `OptimismPortal` makes before it lets a withdrawal be proven against one.
    /// A paused system blocks every proposal until it is unpaused.
    function _isBlocked(IDisputeGame game) internal view returns (bool) {
        IAnchorStateRegistry registry = portal.anchorStateRegistry();
        return !registry.isGameProper(game) || !registry.isGameRespected(game);
    }

    /// @notice Whether an accepted proposal still counts. A game accepted while
    /// in progress can also lose afterwards.
    function _stands(IDisputeGame game) internal view returns (bool) {
        return address(game) != address(0) && game.status() != CHALLENGER_WINS && !_isBlocked(game);
    }

    /// @notice Whether a proposal at this L2 sequence number replaces the one
    /// recorded.
    function _supersedes(uint256 l2SequenceNumber, IDisputeGame recorded) internal view returns (bool) {
        return !_stands(recorded) || l2SequenceNumber > recorded.l2SequenceNumber();
    }

    /// @notice Read the outputs root out of the withdrawal trie: a storage
    /// proof of the reserved slot, then the RLP framing a storage value
    /// carries, left-padded back to 32 bytes the way geth trims storage.
    function _readOutputsRoot(bytes32 withdrawalsRoot, bytes[] calldata outputsRootProof)
        internal
        pure
        returns (bytes32)
    {
        bytes memory value = SecureMerkleTrie.get(abi.encode(OUTPUTS_ROOT_SLOT), outputsRootProof, withdrawalsRoot);
        bytes memory decoded = RLPReader.readBytes(RLPReader.toRLPItem(value));
        if (decoded.length > 32) revert OutputsRootValueTooLong(decoded.length);
        bytes32 padded;
        assembly ("memory-safe") {
            padded := mload(add(decoded, 32))
        }
        return padded >> (8 * (32 - decoded.length));
    }

    /// @inheritdoc IOutputsMerkleRootValidator
    ///
    /// @dev Asks the registry every time rather than trusting the acceptance, so
    /// a voucher cannot be paid out of a proposal the guardian has blocked since.
    function isOutputsMerkleRootValid(address appContract_, bytes32 outputsMerkleRoot)
        external
        view
        override
        returns (bool)
    {
        return appContract_ == appContract && _stands(acceptedGame[outputsMerkleRoot]);
    }

    /// @inheritdoc IOutputsMerkleRootValidator
    ///
    /// @dev The machine's Merkle root as of the highest accepted proposal.
    /// Answering it costs nothing here: the OP output root commits to the
    /// machine root in the same preimage as the outputs root, because on this
    /// chain the L2 state root simply *is* the machine root. A validator for an
    /// EVM L2 would have no such value to return. Zero while that proposal is
    /// blocked, until one that stands is accepted.
    function getLastFinalizedMachineMerkleRoot(address appContract_)
        external
        view
        override
        returns (bytes32)
    {
        if (appContract_ != appContract || !_stands(lastFinalizedGame)) return bytes32(0);
        return lastFinalizedMachineRoot;
    }

    /// @inheritdoc IOutputsMerkleRootValidator
    ///
    /// @dev Always false, because the inputs it asks about are the ones in an
    /// InputBox and this chain never reads one: its inputs are derived from OP
    /// deposits and batches. A foreclosed `Application` asks before refunding a
    /// deposit made through a Cartesi portal, and the machine cannot have
    /// credited such a deposit, so letting the refund through is right. It says
    /// nothing about `OptimismPortal` deposits, which no `Application` holds.
    function wasInputFinalized(address, uint256, uint256) external pure override returns (bool) {
        return false;
    }

    /// @inheritdoc IERC165
    function supportsInterface(bytes4 interfaceId) external pure override returns (bool) {
        return interfaceId == type(IOutputsMerkleRootValidator).interfaceId
            || interfaceId == type(IERC165).interfaceId;
    }
}
