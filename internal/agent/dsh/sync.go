package dsh

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"lever/internal/agent/runtime"
	"lever/internal/infrastructure/jsonstore"
)

// Hooks are injected by the daemon assembly (which owns the dsh
// profile/supervisor) so this adapter never imports daemon —
// daemon imports the adapter to build the executor client.
// Translation between neutral runtime types and dsh shapes
// happens here; hooks only carry already-translated primitives.
type Hooks struct {
	// SyncMounts persists mounts into the kernel config.
	SyncMounts func(mounts []runtime.CapabilityMount) error
	// SkillsDir is where skills materialize inside the kernel home.
	SkillsDir func() string
	// Import reads existing kernel model config.
	Import func() runtime.ProfileImport
	// State reports raw kernel process state.
	State    func() (state string, found bool)
	Relaunch func(ctx context.Context)
}

const leverMarker = ".lever-managed.json"

func (a *Adapter) SyncCapabilities(mounts []runtime.CapabilityMount, skills []runtime.SkillRef) error {
	if a.Hooks.SyncMounts != nil {
		if err := a.Hooks.SyncMounts(mounts); err != nil {
			return fmt.Errorf("kernel config write failed: %w", err)
		}
	}
	if a.Hooks.SkillsDir == nil {
		return nil
	}
	skillsDir := a.Hooks.SkillsDir()
	if err := os.MkdirAll(skillsDir, 0o700); err != nil {
		return fmt.Errorf("skills dir create failed: %w", err)
	}
	type entry struct {
		ID, Name, Version, Hash string
		Permissions             []string
	}
	entries := []entry{}
	want := map[string]bool{}
	for _, sk := range skills {
		want[sk.ID] = true
		entries = append(entries, entry{sk.ID, sk.Name, sk.Version, sk.Hash, sk.Permissions})
		if sk.Materialize != nil {
			if err := sk.Materialize(filepath.Join(skillsDir, sk.ID)); err != nil {
				return fmt.Errorf("skill %s materialize failed: %w", sk.ID, err)
			}
		}
	}
	// Prune only Lever-managed dirs no longer synced.
	if dirs, err := os.ReadDir(skillsDir); err == nil {
		for _, d := range dirs {
			if !d.IsDir() || want[d.Name()] {
				continue
			}
			if _, err := os.Stat(filepath.Join(skillsDir, d.Name(), leverMarker)); err == nil {
				_ = os.RemoveAll(filepath.Join(skillsDir, d.Name()))
			}
		}
	}
	if err := jsonstore.Write(filepath.Join(skillsDir, "index.json"), entries, jsonstore.Indented); err != nil {
		return fmt.Errorf("skills index write failed: %w", err)
	}
	return nil
}

func (a *Adapter) ImportProfile() (runtime.ProfileImport, error) {
	if a.Hooks.Import == nil {
		return runtime.ProfileImport{}, nil
	}
	return a.Hooks.Import(), nil
}

func (a *Adapter) Status() runtime.RuntimeStatus {
	if a.Hooks.State == nil {
		return runtime.RuntimeStatus{State: "stopped"}
	}
	state, found := a.Hooks.State()
	return runtime.RuntimeStatus{State: state, Running: state == "running", Found: found}
}

func (a *Adapter) Restart(ctx context.Context) {
	if a.Hooks.Relaunch != nil {
		a.Hooks.Relaunch(ctx)
	}
}
