package errcode

import "testing"

// Wire values are a contract (front-end, persisted envelopes,
// tests match on them); renaming constants is free, changing
// values is not. Pin the load-bearing ones.
func TestCriticalValuesUnchanged(t *testing.T) {
	cases := map[string]string{
		NeedsApproval:        "needs_approval",
		NodeFailed:           "node_failed",
		NodeTimeout:          "node_timeout",
		CustomNodeTimeout:    "custom_node_timeout",
		PolicyDenied:         "policy_denied",
		ApprovalRejected:     "approval_rejected",
		ModelBusy:            "model_busy",
		ModelNotConfigured:   "model_not_configured",
		ContextTooLong:       "context_too_long",
		RuntimeNotFound:      "runtime_not_found",
		DSHNotFound:          "dsh_not_found",
		BrowserNeedsApproval: "browser_needs_approval",
		BadRequest:           "bad_request",
		NotFound:             "not_found",
		Cancelled:            "cancelled",
		Timeout:              "timeout",
	}
	for got, want := range cases {
		if got != want {
			t.Fatalf("code value %q, want %q", got, want)
		}
	}
}
