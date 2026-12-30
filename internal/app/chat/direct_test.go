package chat_test

import (
	"context"
	"strings"
	"testing"

	appchat "lever/internal/app/chat"
	"lever/internal/model/provider"
)

// M9: direct-chat validation happens before any gateway call.
func TestDirectChatValidatesSettings(t *testing.T) {
	d := &appchat.DirectChat{Settings: func() provider.Settings {
		return provider.Settings{}
	}}
	if _, err := d.Chat(context.Background(), "s", "u"); err == nil ||
		!strings.Contains(err.Error(), "模型 API 未配置完整") {
		t.Fatalf("Chat err = %v", err)
	}
	if _, err := d.ChatStream(context.Background(), "s", "u", nil); err == nil ||
		!strings.Contains(err.Error(), "模型 API 未配置完整") {
		t.Fatalf("ChatStream err = %v", err)
	}
}
