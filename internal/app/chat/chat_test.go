package chat

import "context"
import "testing"

// ADR-0002: discuss without a gateway reports the same 503 the
// unwired model client always did — no direct provider fallback.
func TestDiscussFailsClosedWithoutGateway(t *testing.T) {
	svc := &Service{}
	_, aerr := svc.Discuss(context.Background(),
		Request{Mode: "discuss", Text: "hi"}, nil)
	if aerr == nil || aerr.Status != 503 || aerr.Code != "provider_unavailable" {
		t.Fatalf("aerr = %+v, want 503 provider_unavailable", aerr)
	}
	if meta := svc.Meta(); meta["model"] != "" {
		t.Fatalf("meta model = %v, want empty", meta["model"])
	}
}
