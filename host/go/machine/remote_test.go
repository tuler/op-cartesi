package machine

import (
	"context"
	"math/big"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// These tests drive a real cartesi-jsonrpc-machine server, which is how the
// wire format in jsonrpc.go is pinned to an emulator release rather than
// assumed. They are skipped unless a machine snapshot is provided:
//
//	OP_CARTESI_TEST_SNAPSHOT=/path/to/stored/machine go test ./host/go/machine/
//
// The snapshot must be a rolling template — a machine whose guest consumes
// CMIO inputs — stored by `cartesi-machine --store=<dir>`.
const snapshotEnv = "OP_CARTESI_TEST_SNAPSHOT"

// startServer launches an emulator server on a free port and loads the
// snapshot into it.
func startServer(t *testing.T) *Remote {
	t.Helper()
	snapshot := os.Getenv(snapshotEnv)
	if snapshot == "" {
		t.Skipf("set %s to a stored machine directory to run the emulator tests", snapshotEnv)
	}
	binary, err := exec.LookPath("cartesi-jsonrpc-machine")
	if err != nil {
		t.Skip("cartesi-jsonrpc-machine is not on PATH")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()

	cmd := exec.Command(binary, "--server-address="+addr)
	// The server's output is discarded rather than inherited: forked child
	// servers inherit these descriptors and outlive the parent, so wiring them
	// to the test's stderr leaves the test binary waiting on I/O after the
	// tests have already passed.
	cmd.Stdout, cmd.Stderr = nil, nil
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	ctx := context.Background()
	var remote *Remote
	deadline := time.Now().Add(20 * time.Second)
	for {
		remote, err = DialRemote(ctx, "http://"+addr)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("emulator server never became reachable: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	if loaded, err := remote.Loaded(ctx); err != nil {
		t.Fatal(err)
	} else if loaded {
		t.Fatal("a fresh server should hold no machine")
	}
	if err := remote.Load(ctx, snapshot); err != nil {
		t.Fatalf("loading %s: %v", snapshot, err)
	}
	if loaded, err := remote.Loaded(ctx); err != nil || !loaded {
		t.Fatalf("machine not loaded after machine.load (err=%v)", err)
	}
	return remote
}

// evmAdvance ABI-encodes an input the way Cartesi's guest tools expect to
// receive it, so a stock guest-tools rootfs can decode it.
//
// It is written out here rather than imported from chain/input.go because
// chain depends on this package, not the reverse. Encoding it twice is the
// point: if the two ever drift, the guest stops seeing what the chain thinks
// it sent.
func evmAdvance(t *testing.T, index uint64, payload []byte) []byte {
	t.Helper()
	uint256Ty, _ := abi.NewType("uint256", "", nil)
	addressTy, _ := abi.NewType("address", "", nil)
	bytesTy, _ := abi.NewType("bytes", "", nil)
	args := abi.Arguments{
		{Type: uint256Ty}, // chainId
		{Type: addressTy}, // appContract
		{Type: addressTy}, // msgSender
		{Type: uint256Ty}, // blockNumber
		{Type: uint256Ty}, // blockTimestamp
		{Type: uint256Ty}, // prevRandao
		{Type: uint256Ty}, // index
		{Type: bytesTy},   // payload
	}
	packed, err := args.Pack(
		big.NewInt(901),
		common.HexToAddress("0x0000000000000000000000000000000000000001"),
		common.HexToAddress("0x0000000000000000000000000000000000000002"),
		big.NewInt(1), big.NewInt(1700000000), big.NewInt(0),
		new(big.Int).SetUint64(index),
		payload,
	)
	if err != nil {
		t.Fatal(err)
	}
	selector := crypto.Keccak256([]byte("EvmAdvance(uint256,address,address,uint256,uint256,uint256,uint256,bytes)"))[:4]
	return append(selector, packed...)
}

// sampleRegistration is an owner configuration input for the routed guest
// (docs/EVM-COMPAT.md): registerPortal(uint8,address) addressed to the
// config contract, sent by the owner the devnet snapshot bakes in. It is the
// one input a freshly booted app guest answers with a provable output
// — the registration notice — which is exactly what the outputs-root test
// needs. (A plain ether deposit credits silently: native transfers emit no
// event, matching OP.)
func sampleRegistration(t *testing.T) []byte {
	t.Helper()
	config := common.HexToAddress("0xc751000000000000000000000000000000000002")
	owner := common.HexToAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	uint8Ty, err := abi.NewType("uint8", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	addressTy, err := abi.NewType("address", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := (abi.Arguments{{Type: uint8Ty}, {Type: addressTy}}).Pack(
		uint8(0), common.HexToAddress("0x907a70"))
	if err != nil {
		t.Fatal(err)
	}
	selector := crypto.Keccak256([]byte("registerPortal(uint8,address)"))[:4]
	raw, err := types.NewTx(&types.DepositTx{
		SourceHash: crypto.Keccak256Hash([]byte("outputs root test")),
		From:       owner,
		To:         &config,
		Mint:       new(big.Int),
		Value:      new(big.Int),
		Gas:        1_000_000,
		Data:       append(selector, packed...),
	}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// emptyOutputsTreeRoot is the root of an empty Cartesi outputs Merkle tree.
// The guest reports its own outputs root in the manual yield that ends an
// input, and this constant is what chain.NewOutputTree().Root() computes
// independently on the host. Pinning them here is what proves the host-side
// tree in chain/outputtree.go really is Cartesi's tree; it is written out
// rather than imported because chain depends on this package, not the reverse.
const emptyOutputsTreeRoot = "0x0a162946e56158bac0673e6dd3bdfdc1e4a0e7744a120fdb640050c8d7abe1c6"

// The guest's own outputs commitment must match the one the host computes. If
// these ever diverge, the chain would publish a withdrawals root that no
// Cartesi output proof could satisfy.
func TestRemoteOutputsRootMatchesHostTree(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)
	if err := remote.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}

	// Parked at its first input yield, the guest has produced no outputs, so
	// it reports the empty tree — which must be the root the host computes.
	atBoot, err := remote.GuestOutputsRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if atBoot == (common.Hash{}) {
		t.Skip("this guest does not report an outputs root")
	}
	if atBoot.Hex() != emptyOutputsTreeRoot {
		t.Fatalf("guest reports empty outputs root %s, host computes %s", atBoot, emptyOutputsTreeRoot)
	}

	// After an input that emits an output, the guest's root must move. The
	// input is an owner registration rather than arbitrary bytes because a
	// guest that interprets its inputs — the devnet's routed guest does —
	// has no reason to emit a provable output for something it cannot parse.
	res, err := remote.AdvanceInput(ctx, evmAdvance(t, 0, sampleRegistration(t)), 10_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Outputs) == 0 {
		t.Fatal("the guest emitted nothing at all")
	}
	provable := false
	for _, o := range res.Outputs {
		provable = provable || o.IsProvable()
	}
	if !provable {
		t.Skip("this guest emits no provable output for a deposit")
	}
	if res.GuestOutputsRoot == atBoot {
		t.Error("the guest's outputs root did not change after emitting an output")
	}
	t.Logf("guest outputs root: empty %s -> after one output %s", atBoot, res.GuestOutputsRoot)
}

// A loaded machine must already be waiting for input, and report a stable root
// hash without being run at all. Nothing here advances a cycle: the state the
// chain calls genesis is the state the snapshot was stored in.
func TestRemoteLoadsReadyForInput(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)

	if err := remote.CheckReady(ctx); err != nil {
		t.Fatalf("stored machine is not ready for input: %v", err)
	}
	// Nothing ran, so the cycle counter is exactly where the snapshot left it.
	before, err := remote.readMcycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}
	if after, err := remote.readMcycle(ctx); err != nil {
		t.Fatal(err)
	} else if after != before {
		t.Fatalf("checking readiness advanced the machine from cycle %d to %d", before, after)
	}
	root, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if root == (common.Hash{}) {
		t.Fatal("root hash is zero")
	}
	// Reading it again must not change it: get_root_hash is a pure read.
	again, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again != root {
		t.Fatalf("root hash changed between reads: %s then %s", root, again)
	}
	t.Logf("booted machine root hash %s", root)
}

// Feeding an input must advance the state and surface the guest's emissions.
// This is the full CMIO advance loop — send_cmio_response with a revert hash,
// then receive_cmio_request for each yield.
func TestRemoteAdvanceInput(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)
	if err := remote.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}

	res, err := remote.AdvanceInput(ctx, evmAdvance(t, 0, []byte("hello machine")), 10_000_000_000)
	if err != nil {
		t.Fatalf("advancing: %v", err)
	}
	if !res.Accepted {
		t.Error("the guest rejected the input")
	}
	if res.Cycles == 0 {
		t.Error("no cycles consumed")
	}
	after, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after == before {
		t.Error("state root did not change after consuming an input")
	}

	var outputs, reports int
	for _, e := range res.Outputs {
		switch {
		case e.IsProvable():
			outputs++
		case e.IsReport():
			reports++
		}
	}
	t.Logf("advance consumed %d cycles, emitted %d outputs and %d reports", res.Cycles, outputs, reports)
	if outputs == 0 && reports == 0 {
		t.Error("the guest emitted nothing; the app may not be running")
	}
}

// Forking must produce an independent machine: advancing the fork leaves the
// parent untouched. This is the property the chain's block building and reorg
// handling rest on.
func TestRemoteForkIsolation(t *testing.T) {
	ctx := context.Background()
	parent := startServer(t)
	if err := parent.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}
	before, err := parent.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}

	child, err := parent.Fork(ctx)
	if err != nil {
		t.Fatalf("forking: %v", err)
	}
	defer child.Close(ctx)

	childRoot, err := child.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if childRoot != before {
		t.Fatalf("fork started at %s, want the parent's %s", childRoot, before)
	}
	if _, err := child.AdvanceInput(ctx, evmAdvance(t, 0, []byte("only in the fork")), 10_000_000_000); err != nil {
		t.Fatal(err)
	}

	parentAfter, err := parent.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if parentAfter != before {
		t.Error("advancing the fork changed the parent's state")
	}
	forkAfter, err := child.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if forkAfter == before {
		t.Error("the fork's state did not advance")
	}
}

// The same inputs from the same state must produce the same root hash on
// independent machines. Without this the chain cannot be verified by anyone.
func TestRemoteDeterminism(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)
	if err := remote.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}

	run := func() common.Hash {
		fork, err := remote.Fork(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer fork.Close(ctx)
		for i := range 2 {
			if _, err := fork.AdvanceInput(ctx, evmAdvance(t, uint64(i), []byte("deterministic")), 10_000_000_000); err != nil {
				t.Fatal(err)
			}
		}
		root, err := fork.RootHash(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return root
	}

	first, second := run(), run()
	if first != second {
		t.Fatalf("same inputs produced different roots: %s vs %s", first, second)
	}
	t.Logf("two independent runs agreed on %s", first)
}

// Close must shut down a fork's server process but leave the operator's own
// server running.
func TestRemoteCloseOnlyShutsDownForks(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)

	if err := remote.Close(ctx); err != nil {
		t.Fatalf("closing the dialed server errored: %v", err)
	}
	if loaded, err := remote.Loaded(ctx); err != nil {
		t.Fatalf("the operator's server was shut down by Close: %v", err)
	} else if !loaded {
		t.Error("the operator's machine was unloaded")
	}

	fork, err := remote.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := fork.Close(ctx); err != nil {
		t.Fatalf("closing a fork: %v", err)
	}
	// The fork's server is gone, so any further call must fail.
	if _, err := fork.RootHash(ctx); err == nil {
		t.Error("the fork's server is still answering after Close")
	} else if !strings.Contains(err.Error(), "connect") && !strings.Contains(err.Error(), "EOF") &&
		!strings.Contains(err.Error(), "refused") && !strings.Contains(err.Error(), "reset") {
		t.Logf("fork closed with: %v", err)
	}
}

// bareServer starts an emulator server holding no machine, which is what
// reloading a stored checkpoint needs: machine.load refuses to replace one.
func bareServer(t *testing.T) *Remote {
	t.Helper()
	binary, err := exec.LookPath("cartesi-jsonrpc-machine")
	if err != nil {
		t.Skip("cartesi-jsonrpc-machine is not on PATH")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()

	cmd := exec.Command(binary, "--server-address="+addr)
	cmd.Stdout, cmd.Stderr = nil, nil
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })

	ctx := context.Background()
	deadline := time.Now().Add(20 * time.Second)
	for {
		remote, err := DialRemote(ctx, "http://"+addr)
		if err == nil {
			return remote
		}
		if time.Now().After(deadline) {
			t.Fatalf("emulator server never became reachable: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A checkpoint has to hold the state the machine was in when it was taken, and
// go on holding it while the machine keeps running. Neither is free: the
// emulator's other two sharing modes write the state the machine was *loaded*
// at, succeeding silently, so a checkpoint taken this way reloads to a root
// from before every input it was supposed to include.
func TestRemoteStoreCapturesLiveState(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)
	if err := remote.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}

	for i := range 2 {
		if _, err := remote.AdvanceInput(ctx, evmAdvance(t, uint64(i), sampleRegistration(t)), 10_000_000_000); err != nil {
			t.Fatal(err)
		}
	}
	at, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir() + "/checkpoint"
	if err := remote.Store(ctx, dir); err != nil {
		t.Fatal(err)
	}

	reload := func() common.Hash {
		t.Helper()
		server := bareServer(t)
		if err := server.Load(ctx, dir); err != nil {
			t.Fatalf("loading the checkpoint: %v", err)
		}
		root, err := server.RootHash(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return root
	}
	if got := reload(); got != at {
		t.Fatalf("checkpoint reloads to %s, was taken at %s", got, at)
	}

	// Running on does not reach back into what was written.
	for i := range 2 {
		if _, err := remote.AdvanceInput(ctx, evmAdvance(t, uint64(10+i), sampleRegistration(t)), 10_000_000_000); err != nil {
			t.Fatal(err)
		}
	}
	moved, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if moved == at {
		t.Fatal("the machine did not advance, so this proves nothing")
	}
	if got := reload(); got != at {
		t.Fatalf("after running on, the checkpoint reloads to %s instead of %s", got, at)
	}
}

// Checkpoints come off a fork so the live machine never stalls for the write.
func TestRemoteStoreFromFork(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)
	if err := remote.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.AdvanceInput(ctx, evmAdvance(t, 0, sampleRegistration(t)), 10_000_000_000); err != nil {
		t.Fatal(err)
	}
	at, _ := remote.RootHash(ctx)

	forked, err := remote.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir() + "/checkpoint"
	if err := forked.Store(ctx, dir); err != nil {
		t.Fatal(err)
	}
	forked.Close(ctx)

	server := bareServer(t)
	if err := server.Load(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if got, err := server.RootHash(ctx); err != nil {
		t.Fatal(err)
	} else if got != at {
		t.Fatalf("fork checkpoint reloads to %s, want %s", got, at)
	}

	// The parent must be unharmed by having been forked and stored.
	if _, err := remote.AdvanceInput(ctx, evmAdvance(t, 1, sampleRegistration(t)), 10_000_000_000); err != nil {
		t.Fatalf("the machine broke after a fork stored from it: %v", err)
	}
}

// GetProof must return a proof that actually folds up to the machine's own
// root hash — that is what cartesi_getAccountProof serves, and what an
// external verifier checks against a block's stateRoot.
func TestRemoteGetProof(t *testing.T) {
	ctx := context.Background()
	remote := startServer(t)

	root, err := remote.RootHash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// One 4 KiB page at the accounts drive's well-known start: an aligned
	// range every snapshot has, and the granularity the account-proof RPC
	// uses (chain.proofPageLog2).
	const address, log2Size = uint64(0x80000000000000), uint64(12)
	proof, err := remote.GetProof(ctx, address, log2Size)
	if err != nil {
		t.Fatal(err)
	}
	if proof.TargetAddress != address || proof.Log2TargetSize != log2Size {
		t.Fatalf("proof is for [%#x, 2^%d), want [%#x, 2^%d)", proof.TargetAddress, proof.Log2TargetSize, address, log2Size)
	}
	if proof.RootHash != root {
		t.Fatalf("proof root %s, machine root %s", proof.RootHash, root)
	}
	if n := uint64(len(proof.SiblingHashes)); n != proof.Log2RootSize-log2Size {
		t.Fatalf("%d siblings, want log2RootSize−log2TargetSize = %d", n, proof.Log2RootSize-log2Size)
	}
	// Fold the target hash with the siblings and expect the root. The
	// emulator's documented sibling order has varied across tooling, so try
	// bottom-up (sibling i at tree level log2Size+i) first and top-down as
	// the fallback, requiring exactly one to reproduce the root.
	fold := func(bottomUp bool) common.Hash {
		hash := proof.TargetHash
		for i := range proof.SiblingHashes {
			level := log2Size + uint64(i)
			sibling := proof.SiblingHashes[i]
			if !bottomUp {
				sibling = proof.SiblingHashes[len(proof.SiblingHashes)-1-i]
			}
			if (address>>level)&1 == 0 {
				hash = crypto.Keccak256Hash(hash[:], sibling[:])
			} else {
				hash = crypto.Keccak256Hash(sibling[:], hash[:])
			}
		}
		return hash
	}
	switch {
	case fold(true) == root:
		t.Log("sibling order: bottom-up")
	case fold(false) == root:
		t.Log("sibling order: top-down")
	default:
		t.Fatal("neither sibling order folds the target hash to the root hash")
	}

	// The proof must describe the same bytes ReadMemory serves: hash the page
	// up from its 32-byte leaves and expect the target hash.
	data, err := remote.ReadMemory(ctx, address, 1<<log2Size)
	if err != nil {
		t.Fatal(err)
	}
	level := make([]common.Hash, (1<<log2Size)/32)
	for i := range level {
		level[i] = crypto.Keccak256Hash(data[i*32 : (i+1)*32])
	}
	for len(level) > 1 {
		next := make([]common.Hash, len(level)/2)
		for i := range next {
			next[i] = crypto.Keccak256Hash(level[2*i][:], level[2*i+1][:])
		}
		level = next
	}
	if level[0] != proof.TargetHash {
		t.Fatalf("page bytes hash to %s, proof claims %s", level[0], proof.TargetHash)
	}
}

// TestForkEndpoint covers the address arithmetic that lets a machine server
// run somewhere other than this host: the server reports its forks at the
// address it binds, which for a server reachable over a network is the
// wildcard, and a wildcard is not something a client can dial.
func TestForkEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		parent string
		fork   string
		want   string
	}{
		{"wildcard takes the parent's host", "http://machine:6300", "0.0.0.0:42693", "http://machine:42693"},
		{"loopback parent, loopback fork", "http://127.0.0.1:6300", "0.0.0.0:42693", "http://127.0.0.1:42693"},
		{"ipv6 wildcard", "http://machine:6300", "[::]:42693", "http://machine:42693"},
		{"a named host is meant", "http://machine:6300", "10.1.2.3:42693", "http://10.1.2.3:42693"},
		{"a scheme is kept", "http://machine:6300", "http://0.0.0.0:42693", "http://machine:42693"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := forkEndpoint(tc.parent, tc.fork); got != tc.want {
				t.Errorf("forkEndpoint(%q, %q) = %q, want %q", tc.parent, tc.fork, got, tc.want)
			}
		})
	}
}
