package browser

import (
	"context"
	"time"
)

// ProbeResult is the mini-browser page "试启动检测" outcome: a real
// headless launch + CDP handshake against a throwaway profile,
// not a file-existence stat. Detection alone said "Edge found"
// on machines where every launch died in the singleton handoff;
// this proves the kernel can actually start under Lever.
type ProbeResult struct {
	OK         bool   `json:"ok"`
	Kernel     string `json:"kernel"`
	Actual     string `json:"actual,omitempty"`
	ActualName string `json:"actual_name,omitempty"`
	Path       string `json:"path,omitempty"`
	UserAgent  string `json:"user_agent,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
	Hint       string `json:"hint,omitempty"`
}

// ProbeKernel launches the detected candidate headless with a
// temp per-kernel profile, verifies CDP, and stops it. Exactly
// one candidate is tried (same launch budget as production).
func ProbeKernel(ctx context.Context, kernel, explicit string, noSandbox bool) ProbeResult {
	start := time.Now()
	det := DetectKernel(kernel, explicit)
	res := ProbeResult{Kernel: det.Kernel, Actual: det.Actual,
		ActualName: det.ActualName, Path: det.Path}
	if det.Error != "" {
		res.Error = det.Error
		res.Hint = det.Hint
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
	probeCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	m := New(Config{
		Runtime:        RuntimePlaywright,
		Executable:     det.Path,
		Kernel:         kernel,
		Headless:       true,
		NoSandbox:      noSandbox,
		StartupTimeout: 40 * time.Second,
		IdleTimeout:    -1,
	})
	defer m.Stop(context.Background())
	if err := m.EnsureStarted(probeCtx); err != nil {
		res.Error = err.Error()
		res.Hint = "内核文件存在但试启动失败：按错误分类处理（关闭残留极简浏览器窗口后重试；或换内核/填 executable 全路径）"
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
	res.OK = true
	res.UserAgent = m.Status().UserAgent
	res.DurationMs = time.Since(start).Milliseconds()
	return res
}
