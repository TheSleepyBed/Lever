//go:build !unix && !windows

package daemon

import (
	"fmt"
	"os/exec"
)

// procContainment fallback for platforms without process groups
// or Job Objects: direct-process kill only (documented).
type procContainment interface {
	killTree() error
	cleanup()
}

type otherProc struct{ cmd *exec.Cmd }

func startContained(cmd *exec.Cmd) (procContainment, error) {
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	return &otherProc{cmd: cmd}, nil
}

func (p *otherProc) killTree() error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *otherProc) cleanup() {}
