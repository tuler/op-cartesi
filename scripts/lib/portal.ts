// The L1 half of every OP-path withdrawal, on viem's op-stack actions — the
// same calls the withdrawal guide (viem.sh/op-stack/guides/withdrawals) runs
// against any OP chain: waitToProve finds the dispute game covering the
// withdrawal's block, buildProveWithdrawal fetches the message passer's
// storage proof with eth_getProof, and proveWithdrawal / finalizeWithdrawal
// drive OptimismPortal. The games here are super root games, indexed by L2
// timestamp rather than by block number; viem maps one to the other. The
// withdrawal itself comes off the L2 receipt's MessagePassed log, so callers
// hand over a receipt and nothing else.
//
// One deliberate departure from the guide: no waitToFinalize. It measures
// the proof's age against the caller's wall clock, and this devnet advances
// *anvil's* clock past the delays instead of living through a week of them —
// the two clocks disagree by exactly the amount skipped, so waitToFinalize
// would wait out the real seven days. The devnet plumbing between prove and
// finalize, one jump of anvil's clock, stands in for it.

import { config } from "devnet/env";
import { l1Public, l1Wallet, l2Chain, l2Public } from "devnet/wallet";
import { parseAbi, type TransactionReceipt, toFunctionSelector } from "viem";

const portalDelaysAbi = parseAbi([
    "function proofMaturityDelaySeconds() view returns (uint256)",
    "function disputeGameFinalityDelaySeconds() view returns (uint256)",
]);

// The portal's custom errors, by selector — viem's own portal ABI carries
// none of them, so without this a revert prints four bytes and nothing else.
const portalErrorNames = new Map(
    [
        "OptimismPortal_InvalidRootClaim",
        "OptimismPortal_ProofNotOldEnough",
        "OptimismPortal_Unproven",
        "OptimismPortal_InvalidProofTimestamp",
        "OptimismPortal_ImproperDisputeGame",
        "OptimismPortal_InvalidDisputeGame",
        "OptimismPortal_AlreadyFinalized",
        "OptimismPortal_InvalidMerkleProof",
        "OptimismPortal_InvalidOutputRootProof",
        "OptimismPortal_BadTarget",
        "OptimismPortal_CallPaused",
        "OptimismPortal_GasEstimation",
    ].map((name) => [toFunctionSelector(`${name}()`).toLowerCase(), name]),
);

/** Rethrows a portal revert with its error named, when the selector in the
 * message is one of the portal's. */
function explainPortalRevert(e: unknown): never {
    const match = e instanceof Error ? e.message.match(/0x[0-9a-fA-F]{8}/) : null;
    const name = match && portalErrorNames.get(match[0].toLowerCase());
    if (e instanceof Error && name) {
        e.message = `${name} — ${e.message}`;
    }
    throw e;
}

/** Proves and finalizes the withdrawal carried by an L2 transaction receipt
 * through OptimismPortal. */
export async function proveAndFinalizeWithdrawal(receipt: TransactionReceipt): Promise<void> {
    if (!config.disputeGameFactory) throw new Error("run the devnet with contracts deployed first");
    const l1 = l1Public();
    const l2 = l2Public();
    const caller = l1Wallet(config.callerKey);
    const portal = config.depositContract;

    // 1. Wait for a proposal (a dispute game) at or past the withdrawal's
    // block. waitToProve also lifts the withdrawal off the receipt's
    // MessagePassed log — the log the guest synthesizes for exactly this.
    console.error(`  waiting for a proposal covering L2 block ${receipt.blockNumber}`);
    const { timestamp } = await l2.getBlock({ blockNumber: receipt.blockNumber });
    const { game, withdrawal } = await l1.waitToProve({
        receipt,
        targetChain: l2Chain,
        l2Timestamp: timestamp,
        pollingInterval: 4_000,
    });
    console.error(`  withdrawal ${withdrawal.withdrawalHash}`);
    console.error(`  game ${game.index} proposes the L2 as of timestamp ${game.l2BlockNumber}`);

    // 2. The storage proof against the proposed block: eth_getProof on the
    // message passer, answered from the block's withdrawal trie.
    const proveArgs = await l2.buildProveWithdrawal({ game, withdrawal });

    // 3. Prove.
    await waitL1(l1, caller.proveWithdrawal(proveArgs).catch(explainPortalRevert));
    console.error(`  proven against OptimismPortal at ${portal}`);

    // 4. Outlive both delays — the devnet plumbing the header explains. The
    // proof has to mature, and the game has to have been resolved for the
    // finality delay (the air gap). The permissioned super root game resolves
    // as it is created, so the two run side by side and one jump covers both.
    const delay = (functionName: "proofMaturityDelaySeconds" | "disputeGameFinalityDelaySeconds") =>
        l1.readContract({ address: portal, abi: portalDelaysAbi, functionName });
    const maturity = await delay("proofMaturityDelaySeconds");
    const finality = await delay("disputeGameFinalityDelaySeconds");
    const skip = (maturity > finality ? maturity : finality) + 60n;
    console.error(
        `  advancing anvil time by ${skip}s ` +
            `(proof maturity ${maturity}s, game finality delay ${finality}s)`,
    );
    await l1.request({
        method: "evm_increaseTime" as never,
        params: [Number(skip)] as never,
    });
    await l1.request({ method: "evm_mine" as never, params: [] as never });

    // 5. Finalize: the portal executes the withdrawal's call.
    await waitL1(
        l1,
        caller.finalizeWithdrawal({ targetChain: l2Chain, withdrawal }).catch(explainPortalRevert),
    );
    console.error("  finalized through OptimismPortal");
}

async function waitL1(l1: ReturnType<typeof l1Public>, tx: Promise<`0x${string}`>): Promise<void> {
    const receipt = await l1.waitForTransactionReceipt({ hash: await tx });
    if (receipt.status !== "success")
        throw new Error(`L1 transaction ${receipt.transactionHash} reverted`);
}
