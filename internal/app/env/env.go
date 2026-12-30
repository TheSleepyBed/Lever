// Package env is the application layer for the environment
// wizard + dsh supervision surface: the compose hooks into the
// daemon core, with the confirm gate for dsh download (nothing
// downloads silently; declining records direct mode). The api
// handlers decode and write only; availability is checked in
// the original order via the Has* methods.
package env

import (
	"context"

	"lever/internal/infrastructure/errcode"
)

// Service is the env/dsh use-case set; every hook may be nil in
// partial assemblies.
type Service struct {
	Report        func(ctx context.Context) map[string]any
	Fix           func(ctx context.Context, id string) (string, error)
	DSHStatus     func() map[string]any
	SetAutoStart  func(ctx context.Context, on bool) error
	Install       func() // background; confirm checked here
	InstallStatus func() map[string]any
	Decline       func() error
	SetPath       func(ctx context.Context, path string) (string, string, error)
}

// Error carries the exact HTTP status, error code and message
// the handlers always returned.
type Error struct {
	Status int
	Code   string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

// Fix applies one environment fix.
func (s *Service) FixEnv(ctx context.Context, id string) (map[string]any, *Error) {
	msg, err := s.Fix(ctx, id)
	if err != nil {
		return nil, &Error{400, errcode.EnvFixFailed, err.Error()}
	}
	return map[string]any{"ok": true, "message": msg}, nil
}

// Status is the dsh status payload including install progress.
func (s *Service) Status() map[string]any {
	out := s.DSHStatus()
	if s.InstallStatus != nil {
		out["install"] = s.InstallStatus()
	}
	return out
}

// SetAutoStartEnabled toggles dsh auto-start.
func (s *Service) SetAutoStartEnabled(ctx context.Context, on bool) (map[string]any, *Error) {
	if err := s.SetAutoStart(ctx, on); err != nil {
		return nil, &Error{500, errcode.DSHAutostartFailed, err.Error()}
	}
	return map[string]any{"ok": true, "auto_start": on}, nil
}

// InstallDSH starts the confirmed download. Without confirm it
// returns the prompt payload (needs_confirm) and downloads
// nothing; started reports which branch ran.
func (s *Service) InstallDSH(confirm bool) (out map[string]any, started bool) {
	if !confirm {
		return map[string]any{
			"needs_confirm": true,
			"prompt":        "未找到 DeepSeek Harness。是否下载固定版并安装到 data/tools/dsh？（校验 sha512 哈希；拒绝则进入降级直连模式）",
		}, false
	}
	s.Install()
	return map[string]any{"ok": true, "started": true}, true
}

// DeclineDSH records direct mode.
func (s *Service) DeclineDSH() (map[string]any, *Error) {
	if err := s.Decline(); err != nil {
		return nil, &Error{500, errcode.DSHDeclineFailed, err.Error()}
	}
	return map[string]any{"ok": true, "mode": "direct",
		"mode_label": "降级直连模式：llm 节点直连模型，子 agent / dispatch 不可用"}, nil
}

// SetDSHPath saves a manually entered dsh path (empty clears).
// The backend validates existence + --version before persisting;
// manual path wins over auto-detection.
func (s *Service) SetDSHPath(ctx context.Context, path string) (map[string]any, *Error) {
	resolved, ver, err := s.SetPath(ctx, path)
	if err != nil {
		return nil, &Error{400, errcode.DSHPathInvalid, err.Error()}
	}
	return map[string]any{
		"ok": true, "path": resolved, "version": ver,
		"manual_path": path,
	}, nil
}
