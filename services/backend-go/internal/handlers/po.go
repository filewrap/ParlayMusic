package handlers

import (
	"context"

	"parlay/backend-go/internal/uds"
)

// poStatus answers po.status: the PO-token health snapshot
// (sidecar reachability, cached-token ages, last mint, last
// 403/LOGIN_REQUIRED) from the resolver registry's shared pot
// client. No payload, no chat_id: it is a global engine fact,
// not per-chat state. It never fails on a dead sidecar —
// sidecar_reachable=false + sidecar_error is the answer then,
// so the core's /status card can render the degraded row
// instead of an error. Field contract: contracts/ipc.json
// po.status; consumption notes: docs/PO-TOKEN.md.
func (h *Handlers) poStatus(ctx context.Context, _ uds.Request) (any, error) {
	if h.deps == nil || h.deps.Registry == nil {
		return nil, errEngineUnavailable("resolver registry not configured")
	}
	return h.deps.Registry.POStatus(ctx), nil
}
