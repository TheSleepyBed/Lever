package acp

import (
	"context"
	"strings"
	"testing"
	"time"
)

// R04-01: when dsh does not confirm session/cancel, Prompt must
// not return while the old turn may still hold the model: it
// poisons the session, kills the dsh tree, and returns only
// after the pending call ended and the process exited. The next
// task then respawns a fresh dsh instead of overlapping.
func TestPromptCancelUnconfirmedKillsDSHAndWaits(t *testing.T) {
	old := cancelConfirmTimeout
	cancelConfirmTimeout = 200 * time.Millisecond
	defer func() { cancelConfirmTimeout = old }()

	c := fakeClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(400 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	// SLEEP makes the fake dsh block 30s inside session/prompt
	// and never read the cancel notification.
	_, err := c.RunTask(ctx, t.TempDir(), "SLEEP please")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("err=%v want cancelled", err)
	}
	if !strings.Contains(err.Error(), "killed") {
		t.Fatalf("err should report the kill: %v", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("Prompt took %s; kill+confirm should be prompt", elapsed)
	}
	if c.Running() {
		t.Fatal("dsh still running after unconfirmed cancel kill")
	}
	// The poisoned/discarded session must not resurrect a builder
	// from a late chunk.
	c.handleUpdate([]byte(`{"sessionId":"sess-fake-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"late"}}}`))
	c.mu.Lock()
	_, resurrected := c.sessions["sess-fake-1"]
	c.mu.Unlock()
	if resurrected {
		t.Fatal("late chunk resurrected a discarded session builder")
	}
	// Next task respawns dsh and succeeds — no overlap with the
	// killed turn.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	res, err := c.RunTask(ctx2, t.TempDir(), "hello again")
	if err != nil {
		t.Fatalf("task after kill: %v", err)
	}
	if !strings.Contains(res.Text, "FAKE_OK") {
		t.Fatalf("res.Text=%q", res.Text)
	}
}
