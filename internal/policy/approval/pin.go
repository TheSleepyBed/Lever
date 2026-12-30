package approval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// Hash pinning (ADR-0008): an approval approves exact parameters,
// never a blank cheque. The hash of what the human saw is pinned at
// decision time and re-verified at execution time; a mismatch —
// including a missing pin, which cannot verify anything — refuses
// execution and asks again. Each call site keeps its own payload
// definition (node definition + upstream outputs, task
// role/objective/context, card inputs+config, package contents);
// the pin/verify mechanism itself lives only here.

// ErrHashMismatch is returned by VerifyPinned when the content
// about to execute is not the content that was approved.
var ErrHashMismatch = errors.New("approval: content hash mismatch since approval")

// VerifyPinned checks current against the hash pinned at approval
// time. An empty pin or empty current hash fails closed: approval
// that cannot be tied to exact content must not execute on trust.
func VerifyPinned(pinned, current string) error {
	if pinned == "" || current == "" || pinned != current {
		return fmt.Errorf("%w (pinned %q, current %q)",
			ErrHashMismatch, shortHash(pinned), shortHash(current))
	}
	return nil
}

func shortHash(h string) string {
	if len(h) > 19 {
		return h[:19] + "…"
	}
	return h
}

// HashCanonical is sha256 over the canonical JSON encoding of v
// (map keys sorted by encoding/json), hex-encoded. The payload
// shape is the caller's; the hashing is not re-invented per site.
func HashCanonical(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		raw = []byte(fmt.Sprint(v))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// approvalMarkerKeys are fields that must never influence a content
// hash: approval markers themselves (an approved re-run carries
// them, the carded attempt did not) and model-supplied hash fields
// (a model could forge them; hashes are server-computed only).
var approvalMarkerKeys = map[string]bool{
	"approved": true, "_approved": true, "_outside_approved": true,
	"_outside_approved_paths": true, "_workflow_id": true,
	"_upstream": true, "_plan_moves": true, "_prompt_stack": true,
	"hash": true, "sha256": true,
	"approved_hash": true, "content_hash": true,
}

// StripApprovalMarkers deep-copies v with approvalMarkerKeys
// removed at every map level.
func StripApprovalMarkers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range t {
			if approvalMarkerKeys[k] {
				continue
			}
			out[k] = StripApprovalMarkers(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = StripApprovalMarkers(e)
		}
		return out
	default:
		return v
	}
}

// NodeContentHash is the approval-card hash of one node attempt:
// node identity (type/preset/role/side effect) plus its normalized
// config and resolved inputs, markers stripped. Computed when the
// card is created and recomputed at execution; the two must match
// (VerifyPinned) or the approved parameters were substituted.
func NodeContentHash(nodeType, preset, role, sideEffect string,
	config, resolvedInputs map[string]any) string {
	payload := map[string]any{
		"type": nodeType, "preset": preset, "role": role,
		"side_effect": sideEffect,
		"config":      StripApprovalMarkers(config),
		"inputs":      StripApprovalMarkers(resolvedInputs),
	}
	return "sha256:" + HashCanonical(payload)
}
