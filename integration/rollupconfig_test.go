package integration

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	opcrollup "github.com/tuler/op-cartesi/host/go/rollup"
)

// The field set op-node's rollup.Config declares at v1.22.0. op-node's own
// parser cannot be linked here (see opnode_client.go), so the generated
// document is checked against the schema directly: every key the shim emits
// must be one op-node reads, and every key op-node requires must be present.
var (
	requiredRollupKeys = []string{
		"genesis", "block_time", "seq_window_size", "channel_timeout",
		"l1_chain_id", "l2_chain_id",
		"batch_inbox_address", "deposit_contract_address", "l1_system_config_address",
	}
	knownRollupKeys = map[string]bool{
		"genesis": true, "block_time": true, "max_sequencer_drift": true,
		"seq_window_size": true, "channel_timeout": true,
		"l1_chain_id": true, "l2_chain_id": true,
		"regolith_time": true, "canyon_time": true, "delta_time": true,
		"ecotone_time": true, "fjord_time": true, "granite_time": true,
		"holocene_time": true, "isthmus_time": true, "jovian_time": true,
		"batch_inbox_address": true, "deposit_contract_address": true,
		"l1_system_config_address": true, "chain_op_config": true,
		"alt_da": true, "pectra_blob_schedule_time": true,
		"keep_karst_upgrade_gas": true, "karst_time": true, "lagoon_time": true,
		"settlement_chain_id": true,
	}
	requiredSystemConfigKeys = []string{"batcherAddr", "overhead", "scalar", "gasLimit", "eip1559Params"}
)

func generateRollupJSON(t *testing.T, h *harness) map[string]json.RawMessage {
	t.Helper()
	genesis, err := h.node.BlockByTag(t.Context(), "earliest")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := opcrollup.Build(opcrollup.L2Genesis{
		Hash:      genesis.Hash,
		Timestamp: uint64(genesis.Timestamp),
		GasLimit:  uint64(genesis.GasLimit),
	}, h.rollupParams())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := cfg.Encode(&buf); err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("generated rollup.json is not valid JSON: %v", err)
	}
	return doc
}

// TestGeneratedRollupConfigMatchesOpNodeSchema checks the document the
// `genesis` subcommand writes against op-node's rollup.Config schema, and
// against the chain the shim actually serves.
func TestGeneratedRollupConfigMatchesOpNodeSchema(t *testing.T) {
	h := newHarness(t)
	doc := generateRollupJSON(t, h)

	for _, key := range requiredRollupKeys {
		if _, ok := doc[key]; !ok {
			t.Errorf("rollup.json is missing required key %q", key)
		}
	}
	for key := range doc {
		if !knownRollupKeys[key] {
			t.Errorf("rollup.json has key %q that op-node's rollup.Config does not declare", key)
		}
	}

	var genesis struct {
		L1 struct {
			Hash   string `json:"hash"`
			Number uint64 `json:"number"`
		} `json:"l1"`
		L2 struct {
			Hash   string `json:"hash"`
			Number uint64 `json:"number"`
		} `json:"l2"`
		L2Time       uint64                     `json:"l2_time"`
		SystemConfig map[string]json.RawMessage `json:"system_config"`
	}
	if err := json.Unmarshal(doc["genesis"], &genesis); err != nil {
		t.Fatalf("genesis section does not match op-node's shape: %v", err)
	}

	// The config must describe the chain this node actually serves, or op-node
	// would derive against a genesis block the engine does not have.
	served, err := h.node.BlockByTag(t.Context(), "earliest")
	if err != nil {
		t.Fatal(err)
	}
	if genesis.L2.Hash != served.Hash.Hex() {
		t.Errorf("rollup.json L2 genesis hash %s, but the engine serves %s", genesis.L2.Hash, served.Hash)
	}
	if genesis.L2.Number != 0 {
		t.Errorf("rollup.json L2 genesis number %d, want 0", genesis.L2.Number)
	}
	if genesis.L2Time != uint64(served.Timestamp) {
		t.Errorf("rollup.json l2_time %d, but genesis block timestamp is %d", genesis.L2Time, uint64(served.Timestamp))
	}
	for _, key := range requiredSystemConfigKeys {
		if _, ok := genesis.SystemConfig[key]; !ok {
			t.Errorf("system_config is missing required key %q", key)
		}
	}

	// Every supported fork activates at genesis. op-node picks the Engine API
	// version from these timestamps, so a missing one silently downgrades the
	// protocol rather than failing loudly.
	for _, fork := range []string{"regolith_time", "canyon_time", "delta_time", "ecotone_time", "fjord_time", "granite_time", "holocene_time", "isthmus_time"} {
		raw, ok := doc[fork]
		if !ok {
			t.Errorf("%s is not activated; op-node would select the wrong Engine API version", fork)
			continue
		}
		if string(raw) != "0" {
			t.Errorf("%s = %s, want activation at genesis (0)", fork, raw)
		}
	}
	// Jovian requires a minimum-base-fee field the shim does not implement, so
	// it must be absent rather than set to some future time.
	if _, ok := doc["jovian_time"]; ok {
		t.Error("jovian_time is set, but the shim does not implement its minimum-base-fee field")
	}
}

// op-node refuses to start without chain_op_config on any chain it cannot find
// in its bundled superchain registry, which is every chain this generates.
func TestRollupConfigHasChainOpConfig(t *testing.T) {
	h := newHarness(t)
	doc := generateRollupJSON(t, h)

	raw, ok := doc["chain_op_config"]
	if !ok {
		t.Fatal("chain_op_config is absent; op-node would refuse to start")
	}
	var opCfg struct {
		Elasticity        uint64  `json:"eip1559Elasticity"`
		Denominator       uint64  `json:"eip1559Denominator"`
		DenominatorCanyon *uint64 `json:"eip1559DenominatorCanyon"`
	}
	if err := json.Unmarshal(raw, &opCfg); err != nil {
		t.Fatal(err)
	}
	if opCfg.Elasticity == 0 || opCfg.Denominator == 0 {
		t.Errorf("chain_op_config has zero fee parameters: %s", raw)
	}
	if opCfg.DenominatorCanyon == nil || *opCfg.DenominatorCanyon == 0 {
		t.Error("eip1559DenominatorCanyon is unset; Canyon is active from genesis")
	}
}

// op-node refuses to start on a config whose genesis scalar is zero, so the
// generator must always emit one — a chain that cannot start is worse than one
// with imperfect fee parameters.
func TestRollupConfigHasNonZeroScalar(t *testing.T) {
	h := newHarness(t)
	doc := generateRollupJSON(t, h)

	var genesis struct {
		SystemConfig struct {
			Scalar      string `json:"scalar"`
			BatcherAddr string `json:"batcherAddr"`
			GasLimit    uint64 `json:"gasLimit"`
		} `json:"system_config"`
	}
	if err := json.Unmarshal(doc["genesis"], &genesis); err != nil {
		t.Fatal(err)
	}
	zero := "0x" + strings.Repeat("00", 32)
	if genesis.SystemConfig.Scalar == zero {
		t.Error("genesis scalar is zero; op-node would refuse to start")
	}
	// The Ecotone layout: version byte 1, then the fee scalars at the end.
	if !strings.HasPrefix(genesis.SystemConfig.Scalar, "0x01") {
		t.Errorf("scalar %s does not carry the Ecotone version byte", genesis.SystemConfig.Scalar)
	}
	if genesis.SystemConfig.BatcherAddr == "0x"+strings.Repeat("00", 20) {
		t.Error("batcher address is zero; op-node would refuse to start")
	}
	if genesis.SystemConfig.GasLimit == 0 {
		t.Error("gas limit is zero; op-node would refuse to start")
	}
}

// The SystemConfig must seed the Holocene EIP-1559 parameters that the shim
// writes into its genesis header, or op-node and the engine would disagree
// about the chain's fee parameters from block 1 onward.
func TestRollupConfigSeedsEIP1559Params(t *testing.T) {
	h := newHarness(t)
	doc := generateRollupJSON(t, h)

	var sysCfg struct {
		SystemConfig struct {
			EIP1559Params string `json:"eip1559Params"`
		} `json:"system_config"`
	}
	if err := json.Unmarshal(doc["genesis"], &sysCfg); err != nil {
		t.Fatal(err)
	}
	const want = "0x000000fa00000006" // denominator 250, elasticity 6
	if sysCfg.SystemConfig.EIP1559Params != want {
		t.Errorf("eip1559Params %s, want %s", sysCfg.SystemConfig.EIP1559Params, want)
	}
}
