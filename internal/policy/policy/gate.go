package policy

import "lever/internal/policy/approval"

// The unified risk-operation chain (ADR-0008):
//
//	request -> Policy check (Decide*) -> Gate verdict ->
//	allow: execute | need approval: card + human decision ->
//	execute only if the approved parameters still hash to the
//	pinned hash | deny: never execute.
//
// Gate is the single place that folds a Decision, the
// auto-approve ceiling, a prior human approval and its hash pin
// into that verdict. Call sites (outer node gate, inner subgraph
// scan) differ only in the options they pass, never in the logic.

// Verdict is Gate's outcome for one risk operation.
type Verdict int

const (
	VerdictAllow Verdict = iota
	VerdictNeedApproval
	VerdictDeny
)

func (v Verdict) String() string {
	switch v {
	case VerdictAllow:
		return "allow"
	case VerdictNeedApproval:
		return "need_approval"
	default:
		return "deny"
	}
}

// GateOptions carries the call-site context Gate folds in.
type GateOptions struct {
	// AutoMaxLevel is the configured auto-approve ceiling:
	// need-approval operations at or below it run without a card.
	// Negative means no ceiling (inner subgraph batch scan: one
	// approval covers every round, so nothing auto-approves).
	AutoMaxLevel int
	// Approved reports this attempt is the human-approved re-run.
	Approved bool
	// PinnedHash is the content hash pinned when the human
	// approved; CurrentHash is the same payload hashed now, at
	// execution. Both empty = no card pin exists for this attempt
	// (container-approved inner node, scheduler-only approval):
	// the covering approval's own pin guards it. Either one set
	// means the pin must verify exactly, or the operation is
	// carded again instead of executing substituted parameters.
	PinnedHash  string
	CurrentHash string
}

// Gate folds dec + opts into one verdict. Reason explains a
// need-approval/deny verdict for the card; it is dec.Reason
// except for the hash-mismatch re-card.
func Gate(dec Decision, opts GateOptions) (Verdict, string) {
	return gate(dec, opts, false)
}

// GateModel is Gate with the English model-facing reason, for
// node envelopes that downstream model nodes / the main agent
// read. The verdict logic is identical.
func GateModel(dec Decision, opts GateOptions) (Verdict, string) {
	return gate(dec, opts, true)
}

func gate(dec Decision, opts GateOptions, model bool) (Verdict, string) {
	reason := dec.Reason
	if model {
		reason = dec.ModelReason()
	}
	if dec.Allow {
		return VerdictAllow, reason
	}
	// L4 is forbidden outright, and readonly denial is expressed
	// as L4: a prior approval never overrides either.
	if dec.Level >= L4 {
		return VerdictDeny, reason
	}
	if !dec.NeedApproval {
		// Not allowed, not cardable, below L4: unreachable from
		// Decide* today; fail closed rather than fall through to
		// execution.
		return VerdictDeny, reason
	}
	if opts.Approved {
		if opts.PinnedHash == "" && opts.CurrentHash == "" {
			return VerdictAllow, reason
		}
		if err := approval.VerifyPinned(opts.PinnedHash, opts.CurrentHash); err != nil {
			if model {
				return VerdictNeedApproval,
					"Content changed after approval; re-approval is required (approved parameters do not match execution parameters)"
			}
			return VerdictNeedApproval,
				"批准后内容已变化，需重新审批（批准参数与执行参数不一致）"
		}
		return VerdictAllow, reason
	}
	if int(dec.Level) <= opts.AutoMaxLevel {
		return VerdictAllow, reason
	}
	return VerdictNeedApproval, reason
}
