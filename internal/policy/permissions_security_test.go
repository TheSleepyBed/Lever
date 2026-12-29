package policy

import (
	"os"
	"path/filepath"
	"testing"

	"lever/internal/state"
)

func fileNode(preset string, inputs map[string]any) state.Node {
	return state.Node{ID: "n", Type: state.NodeFile, Preset: preset, Inputs: inputs}
}

// P0-2: secret paths are a hard gate in approval mode for every
// action and every NodePaths entry, whitelist cannot exempt.
func TestSecretPathsHardGate(t *testing.T) {
	ws := t.TempDir()
	approval := Permissions{Mode: ModeApproval}
	cases := []state.Node{
		fileNode("file_read", map[string]any{"path": ".env"}),
		fileNode("file_write", map[string]any{"path": ".ssh/authorized_keys", "content": "x"}),
		fileNode("file_move", map[string]any{"from": "evil", "to": ".env"}),
		fileNode("file_copy", map[string]any{"from": "id_rsa", "to": "copy.txt"}),
		fileNode("file_trash", map[string]any{"path": "cert.pem"}),
		fileNode("file_move", map[string]any{"plan": []any{
			map[string]any{"from": "a.txt", "to": "b.txt"},
			map[string]any{"from": "c.txt", "to": ".env"},
		}}),
		fileNode("file_read", map[string]any{"path": "data/permissions.json"}),
		fileNode("file_read", map[string]any{"path": "data/agent-token"}),
	}
	for i, n := range cases {
		if d := DecideWithPermissionsInWorkspace(n, approval, ws); d.Allow || !d.NeedApproval {
			t.Errorf("case %d (%s): secret path must need approval, got %+v", i, n.Preset, d)
		}
	}
	wl := Permissions{Mode: ModeApproval, Whitelist: []WhitelistRule{
		{Action: "read", Path: ws}, {Path: ws},
	}}
	read := fileNode("file_read", map[string]any{"path": filepath.Join(ws, ".env")})
	if d := DecideWithPermissionsInWorkspace(read, wl, ws); d.Allow || !d.NeedApproval {
		t.Errorf("whitelist must not exempt secret path: %+v", d)
	}
	ro := Permissions{Mode: ModeReadonly}
	if d := DecideWithPermissionsInWorkspace(cases[0], ro, ws); d.Allow || d.NeedApproval {
		t.Errorf("readonly must deny secret read: %+v", d)
	}
}

// P1-2: sensitive destinations and expanded script extensions.
func TestSensitiveAndScriptDestinations(t *testing.T) {
	ws := t.TempDir()
	approval := Permissions{Mode: ModeApproval}
	for _, dest := range []string{
		".git/hooks/pre-commit", ".github/workflows/ci.yml", ".bashrc",
		".zshrc", ".config/autostart/x.desktop", ".git/config",
		"run.fish", "mod.psm1", "page.hta", "evil.ps1.", "evil.sh:stream",
		".vscode/tasks.json",
	} {
		n := fileNode("file_write", map[string]any{"path": dest, "content": "x"})
		if d := DecideWithPermissionsInWorkspace(n, approval, ws); d.Allow || !d.NeedApproval {
			t.Errorf("write %s must need approval, got %+v", dest, d)
		}
		mv := fileNode("file_move", map[string]any{"from": "a.txt", "to": dest})
		if d := DecideWithPermissionsInWorkspace(mv, approval, ws); d.Allow || !d.NeedApproval {
			t.Errorf("move to %s must need approval, got %+v", dest, d)
		}
	}
	// New ordinary code file stays exempt.
	n := fileNode("file_write", map[string]any{"path": "new_main.go", "content": "x"})
	if d := DecideWithPermissionsInWorkspace(n, approval, ws); !d.Allow {
		t.Errorf("new code file should be exempt: %+v", d)
	}
}

// Workspace-internal paths need no approval (user rule, v0.30
// patch): overwriting inside the workspace is allowed; outside
// still cards once, then the remembered path rule exempts.
func TestOverwriteNeedsApproval(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	approval := Permissions{Mode: ModeApproval}
	for _, n := range []state.Node{
		fileNode("file_write", map[string]any{"path": "main.go", "content": "new", "overwrite": true}),
		fileNode("file_move", map[string]any{"from": "a.txt", "to": "main.go", "overwrite": true}),
		fileNode("file_copy", map[string]any{"from": "a.txt", "to": "main.go", "overwrite": true}),
		fileNode("file_write", map[string]any{"path": filepath.Join(ws, "main.go"), "content": "new", "overwrite": true}),
	} {
		if d := DecideWithPermissionsInWorkspace(n, approval, ws); !d.Allow {
			t.Errorf("%s workspace-internal overwrite must be allowed: %+v", n.Preset, d)
		}
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "main.go"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	outNode := fileNode("file_write", map[string]any{"path": filepath.Join(outside, "main.go"), "content": "new", "overwrite": true})
	if d := DecideWithPermissionsInWorkspace(outNode, approval, ws); d.Allow || !d.NeedApproval {
		t.Errorf("outside overwrite must need approval once: %+v", d)
	}
	write := outNode
	pathWL := Permissions{Mode: ModeApproval, Whitelist: []WhitelistRule{{Path: outside}}}
	if d := DecideWithPermissionsInWorkspace(write, pathWL, ws); !d.Allow {
		t.Errorf("path whitelist should exempt overwrite: %+v", d)
	}
	actionWL := Permissions{Mode: ModeApproval, Whitelist: []WhitelistRule{{Action: "write_file"}}}
	if d := DecideWithPermissionsInWorkspace(write, actionWL, ws); d.Allow {
		t.Errorf("action-only whitelist must not exempt overwrite: %+v", d)
	}
}

// P1-7: whitelist matching is Clean/absolutized; action-only rules
// never exempt outside paths; empty/root rules are invalid.
func TestWhitelistMatchingHardening(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	// /ws/../etc must not match a /ws rule.
	p := Permissions{Mode: ModeApproval, Whitelist: []WhitelistRule{{Path: ws}}}
	if p.WhitelistedPath("read", ws+"/../etc/passwd") {
		t.Error("dot-dot escape must not match whitelist prefix")
	}
	// Action-only rule does not exempt workspace-outside.
	actionOnly := Permissions{Mode: ModeApproval, Whitelist: []WhitelistRule{{Action: "execute"}}}
	shell := state.Node{ID: "s", Type: state.NodeTool, Preset: "shell",
		Inputs: map[string]any{"script": "ls", "dir": outside}}
	if d := DecideWithPermissionsInWorkspace(shell, actionOnly, ws); d.Allow || !d.NeedApproval {
		t.Errorf("action-only whitelist must not exempt outside/execute: %+v", d)
	}
	if err := ValidateWhitelistRule(WhitelistRule{}); err == nil {
		t.Error("empty+empty rule must be invalid")
	}
	if err := ValidateWhitelistRule(WhitelistRule{Path: "/"}); err == nil {
		t.Error("root path rule must be invalid")
	}
	if err := ValidateWhitelistRule(WhitelistRule{Path: `C:\`}); err == nil {
		t.Error("windows root rule must be invalid")
	}
	if err := SavePermissions(t.TempDir(), Permissions{Mode: ModeApproval,
		Whitelist: []WhitelistRule{{}}}); err == nil {
		t.Error("SavePermissions must reject empty+empty rule")
	}
}

// P0-3: upstream exemption covers only listed outside paths and
// only the outside item; execute/delete still gate.
func TestOutsideExemptOnlyListedPaths(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	approval := Permissions{Mode: ModeApproval}
	from := filepath.Join(outside, "a.txt")
	to := filepath.Join(outside, "docs", "a.txt")
	move := fileNode("file_move", map[string]any{"plan": []any{
		map[string]any{"from": from, "to": to},
	}})
	if d := DecideWithOutsideExempt(move, approval, ws, []string{from, to}); !d.Allow {
		t.Errorf("listed plan move should be exempt: %+v", d)
	}
	if d := DecideWithOutsideExempt(move, approval, ws, []string{from}); d.Allow || !d.NeedApproval {
		t.Errorf("unlisted outside path must still gate: %+v", d)
	}
	shell := state.Node{ID: "s", Type: state.NodeTool, Preset: "shell",
		Inputs: map[string]any{"script": "rm -rf x", "dir": outside}}
	if d := DecideWithOutsideExempt(shell, approval, ws, []string{outside}); d.Allow || !d.NeedApproval {
		t.Errorf("shell must still need its own approval: %+v", d)
	}
	del := fileNode("file_trash", map[string]any{"path": from})
	if d := DecideWithOutsideExempt(del, approval, ws, []string{from}); d.Allow || !d.NeedApproval {
		t.Errorf("delete must still need its own approval: %+v", d)
	}
}
