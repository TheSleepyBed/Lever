package env

// Per-task agent identity (stage-1 owner injection).
//
// The collaboration MCP server is resident: dsh spawns it once
// from the profile mount, so a per-task LEVER_TASK_ID in the
// daemon's process environment can never reach the already
// running MCP process — every sub-agent used to share the
// "sub-agent" browser owner (same default session, pages and
// cookies across consecutive tasks).
//
// The daemon therefore publishes the currently dispatched
// task's identity in two channels at dispatch time:
//
//   - process environment LEVER_TASK_ID / LEVER_COLLAB_DEPTH
//     (plus the profile envAllowlist, so any MCP process dsh
//     (re)spawns during the task inherits the right identity);
//   - this identity file in the data dir, which the resident
//     MCP re-reads on every browser call — the same pattern as
//     the agent-token file it already re-reads per call.
//
// Execution is serial under the single-model lease, so at most
// one task identity is live at a time. The daemon clears the
// file when the task ends and at startup (crash leftovers);
// readers treat a missing/unparseable file as "no task running"
// (the main agent).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// AgentIdentityFile is the identity file name inside the data dir.
const AgentIdentityFile = "agent-identity.json"

// AgentIdentity is the dispatched sub-agent task identity.
type AgentIdentity struct {
	TaskID    string    `json:"task_id"`
	AgentID   string    `json:"agent_id"`
	Depth     int       `json:"depth"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WriteAgentIdentity atomically publishes the identity for the
// task being dispatched (0600: it names the live task).
func WriteAgentIdentity(dataDir string, id AgentIdentity) error {
	if dataDir == "" || id.TaskID == "" {
		return nil
	}
	if id.UpdatedAt.IsZero() {
		id.UpdatedAt = time.Now()
	}
	raw, err := json.Marshal(id)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dataDir, AgentIdentityFile+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dataDir, AgentIdentityFile))
}

// ReadAgentIdentity returns the live task identity, or
// ok=false when no task is dispatched (file absent/corrupt).
func ReadAgentIdentity(dataDir string) (AgentIdentity, bool) {
	if dataDir == "" {
		return AgentIdentity{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, AgentIdentityFile))
	if err != nil {
		return AgentIdentity{}, false
	}
	var id AgentIdentity
	if json.Unmarshal(raw, &id) != nil || id.TaskID == "" {
		return AgentIdentity{}, false
	}
	return id, true
}

// ClearAgentIdentity removes the identity file. When taskID is
// non-empty it only clears a file still naming that task, so a
// finishing task cannot erase a successor's identity.
func ClearAgentIdentity(dataDir, taskID string) {
	if dataDir == "" {
		return
	}
	if taskID != "" {
		if cur, ok := ReadAgentIdentity(dataDir); ok && cur.TaskID != taskID {
			return
		}
	}
	_ = os.Remove(filepath.Join(dataDir, AgentIdentityFile))
}
