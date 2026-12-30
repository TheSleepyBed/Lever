package settings

import (
	"context"
	"testing"

	"lever/internal/model/provider"
)

func strptr(s string) *string { return &s }

// P2-5: changing base_url origin clears the stored key unless a new
// key is supplied or keeping it is explicitly confirmed.
func TestClearKeyOnOriginChange(t *testing.T) {
	next := provider.Settings{BaseURL: "https://evil.example/v1", APIKey: "old-key"}
	clearKeyOnOriginChange(&next, "https://api.example.com/v1",
		Request{BaseURL: strptr("https://evil.example/v1")})
	if next.APIKey != "" {
		t.Fatal("key must be cleared on origin change")
	}
	next.APIKey = "old-key"
	clearKeyOnOriginChange(&next, "https://api.example.com/v1",
		Request{BaseURL: strptr("https://api.example.com/v2")})
	if next.APIKey != "old-key" {
		t.Fatal("same-origin path change must keep key")
	}
	clearKeyOnOriginChange(&next, "https://api.example.com/v1",
		Request{BaseURL: strptr("https://other.example/v1"), KeepAPIKey: true})
	if next.APIKey != "old-key" {
		t.Fatal("explicit keep_api_key must keep key")
	}
	if validAPIKeyEnvName("AWS_SECRET_ACCESS_KEY") || validAPIKeyEnvName("PATH") ||
		!validAPIKeyEnvName("OPENAI_API_KEY") {
		t.Fatal("apiKeyEnv whitelist wrong")
	}
}

// ADR-0002: the connection test fails closed without a gateway
// instead of probing the provider directly.
func TestConnectionFailsClosedWithoutGateway(t *testing.T) {
	svc := &Service{LLM: provider.New("http://127.0.0.1:1/v1", "m", 0, nil, nil)}
	res := svc.testConnection(context.Background())
	if res.OK || res.Error != "model gateway unavailable" {
		t.Fatalf("res = %+v, want fail-closed", res)
	}
}
