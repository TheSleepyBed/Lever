//go:build !unix && !windows

package tools

import (
	"fmt"
	"os/exec"
)

// Fallback for platforms that are neither Unix nor Windows: only the
// direct child can be killed; descendants are NOT contained. P0
// targets Linux and Windows, which have real implementations.
type otherProc struct{ cmd *exec.Cmd }

func startContained(cmd *exec.Cmd) (platformProc, error) {
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tools: RunLimited: start %s: %w", cmd.Path, err)
	}
	return &otherProc{cmd: cmd}, nil
}

func (p *otherProc) killTree() error {
	if p.cmd.Process != nil {
		return p.cmd.Process.Kill()
	}
	return nil
}

func (p *otherProc) cleanup() {}
