package policy

import (
	"testing"

	"lever/internal/state"
)

func TestPermissionModes(t *testing.T) {
	writeCode := state.Node{Type: state.NodeFile, Preset: "file_write",
		Config: map[string]any{"path": "main.go"}}
	writeScript := state.Node{Type: state.NodeFile, Preset: "file_write",
		Config: map[string]any{"path": "run.ps1"}}
	del := state.Node{Type: state.NodeFile, Preset: "file_trash",
		Config: map[string]any{"path": "a.txt"}}
	move := state.Node{Type: state.NodeFile, Preset: "file_move",
		Config: map[string]any{"path": "a.txt"}}
	approval := Permissions{Mode: ModeApproval}
	if d := DecideWithPermissions(writeCode, approval); !d.Allow {
		t.Errorf("write code should be exempt: %+v", d)
	}
	if d := DecideWithPermissions(writeScript, approval); !d.NeedApproval {
		t.Errorf("write script needs approval: %+v", d)
	}
	if d := DecideWithPermissions(del, approval); !d.NeedApproval {
		t.Errorf("delete needs approval: %+v", d)
	}
	if d := DecideWithPermissions(move, approval); !d.Allow {
		t.Errorf("move exempt: %+v", d)
	}
	ro := Permissions{Mode: ModeReadonly}
	if d := DecideWithPermissions(writeCode, ro); d.Allow || d.NeedApproval {
		t.Errorf("readonly denies write: %+v", d)
	}
	full := Permissions{Mode: ModeFull}
	if d := DecideWithPermissions(del, full); !d.Allow {
		t.Errorf("full allows: %+v", d)
	}
	wl := Permissions{Mode: ModeApproval,
		Whitelist: []WhitelistRule{{Action: "delete", Path: "a.txt"}}}
	if d := DecideWithPermissions(del, wl); !d.Allow {
		t.Errorf("whitelist allows: %+v", d)
	}
}

func TestOutsideWorkspaceApproval(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	node := state.Node{Type: state.NodeFile, Preset: "file_walk",
		Inputs: map[string]any{"path": outside}}
	d := DecideWithPermissionsInWorkspace(node, Permissions{Mode: ModeApproval}, ws)
	if !d.NeedApproval {
		t.Errorf("outside walk needs approval: %+v", d)
	}
	wl := Permissions{Mode: ModeApproval, Whitelist: []WhitelistRule{{Path: outside}}}
	if d := DecideWithPermissionsInWorkspace(node, wl, ws); !d.Allow {
		t.Errorf("whitelisted outside allows: %+v", d)
	}
	if d := DecideWithPermissionsInWorkspace(node, Permissions{Mode: ModeReadonly}, ws); d.Allow || d.NeedApproval {
		t.Errorf("readonly outside denied: %+v", d)
	}
	if d := DecideWithPermissionsInWorkspace(node, Permissions{Mode: ModeFull}, ws); !d.Allow {
		t.Errorf("full outside allows: %+v", d)
	}
	move := state.Node{Type: state.NodeFile, Preset: "file_move",
		Inputs: map[string]any{"plan": []any{map[string]any{
			"from": outside + "/a.txt", "to": outside + "/docs/a.txt"}}}}
	if d := DecideWithPermissionsInWorkspace(move, Permissions{Mode: ModeApproval}, ws); !d.NeedApproval {
		t.Errorf("outside move plan needs approval: %+v", d)
	}
}
