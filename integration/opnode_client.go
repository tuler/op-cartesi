package integration

import (
	"context"

	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// engineClient issues the same Engine API calls, with the same method names,
// argument order and types, as op-node's sources.EngineAPIClient at v1.20.2.
// The devnet runs a newer op-node. v1.20.2 is the last release that builds
// against op-geth, which the shim links: from v1.21.0 the monorepo uses
// upstream go-ethereum instead.
//
// op-node's own client is not imported directly because op-service/sources
// transitively pulls in op-core/superchain, whose //go:embed of a generated
// superchain-configs.zip is absent from the published module — that package
// cannot be built from the module cache. The types crossing the wire here
// (eth.PayloadAttributes, eth.ExecutionPayload, eth.ForkchoiceState, ...) are
// still op-node's genuine types from op-service/eth, so the serialization
// being exercised is the real thing. Swap this for sources.EngineAPIClient if
// the upstream module becomes consumable.
type engineClient struct {
	rpc caller
}

func newEngineClient(c caller) *engineClient {
	return &engineClient{rpc: c}
}

// caller is what this suite needs of a JSON-RPC client: rpc.Client satisfies
// it, and so does the recorder that captures a run into a transcript.
type caller interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

func (e *engineClient) ForkchoiceUpdate(ctx context.Context, fc *eth.ForkchoiceState, attrs *eth.PayloadAttributes) (*eth.ForkchoiceUpdatedResult, error) {
	var result eth.ForkchoiceUpdatedResult
	if err := e.rpc.CallContext(ctx, &result, "engine_forkchoiceUpdatedV3", fc, attrs); err != nil {
		return nil, err
	}
	return &result, nil
}

// The payload methods are V4 only, mirroring op-node's own version selection:
// Config.NewPayloadVersion and GetPayloadVersion switch to V4 at Isthmus, and
// this chain is Isthmus from genesis. Forkchoice stays V3, which is what
// op-node calls for every fork from Ecotone on.
func (e *engineClient) GetPayload(ctx context.Context, info eth.PayloadInfo) (*eth.ExecutionPayloadEnvelope, error) {
	var result eth.ExecutionPayloadEnvelope
	if err := e.rpc.CallContext(ctx, &result, "engine_getPayloadV4", info.ID); err != nil {
		return nil, err
	}
	return &result, nil
}

func (e *engineClient) NewPayload(ctx context.Context, payload *eth.ExecutionPayload, parentBeaconBlockRoot *common.Hash) (*eth.PayloadStatusV1, error) {
	var result eth.PayloadStatusV1
	err := e.rpc.CallContext(ctx, &result, "engine_newPayloadV4", payload, []common.Hash{}, parentBeaconBlockRoot, []hexutil.Bytes{})
	if err != nil {
		return nil, err
	}
	return &result, nil
}
