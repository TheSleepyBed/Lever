package browser

// Browser 2.0 Phase 4: launch-failure classification.
//
// Each failed candidate is classified from its own stderr (plus
// exit detail) into exactly one cause class with English
// guidance (it reaches the model via the launch error). Ordering is specific-before-generic so that, e.g.,
// a remote-debugging policy block is not flattened into
// "permission", a missing DLL is not "policy", and a policy /
// permission / dependency exit is NEVER reported as "headed
// needs a desktop session" (the old blanket misdiagnosis).
// Headless failures never blame the desktop either. Unknown
// stderr says unknown instead of guessing.

import "strings"

// LaunchFailureClass is the structured classification of one
// failed launch attempt.
type LaunchFailureClass struct {
	// Code: policy_blocked | remote_debugging_blocked |
	// permission_denied | missing_dependency | sandbox_failed |
	// profile_locked | disk_full | port_in_use | gpu_failed |
	// bad_executable | no_display | empty_stderr | unknown
	Code string
	// Summary is the English one-line cause + guidance carried
	// by the launch error to the model (and shown in the UI).
	Summary string
}

func classifyLaunchFailureDetail(stderr string, headless bool) LaunchFailureClass {
	low := strings.ToLower(stderr)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(low, s) {
				return true
			}
		}
		return false
	}
	switch {
	// Kernel policy specifically killing remote debugging: the
	// browser may even stay running with CDP never coming up.
	case has("remote debugging", "remote-debugging", "devtools") &&
		has("policy", "disallowed", "not allowed", "blocked", "disabled by", "administrator", "策略", "禁止"):
		return LaunchFailureClass{"remote_debugging_blocked",
			"Blocked by browser enterprise policy: remote debugging (CDP) is disabled by policy (commonly the DeveloperToolsAvailability/RemoteDebuggingAllowed policy on managed Edge/Chrome); ask the administrator to allow it, or switch to an unmanaged kernel (Settings -> Mini browser -> kernel). This is not a desktop-session problem"}
	// Enterprise/system policy, AppLocker/WDAC, AV blocks.
	case has("managed by your organization", "managed by", "group policy",
		"blocked by administrator", "administrator has blocked", "your administrator",
		"applocker", "device guard", "code integrity", "windows defender application control",
		"this app has been blocked", "application blocked", "组策略", "被管理员阻止",
		"策略阻止", "策略禁止"):
		return LaunchFailureClass{"policy_blocked",
			"Blocked by system/enterprise policy (group policy/AppLocker/antivirus; stderr explicitly says policy/administrator); ask the administrator to allow this browser, or switch browser kernel. This is not a desktop-session problem"}
	case has("policy", "策略"):
		return LaunchFailureClass{"policy_blocked",
			"Blocked by browser/system policy (stderr contains policy); check group policy and browser enterprise policy, or switch browser kernel. This is not a desktop-session problem"}
	// Missing runtime dependency / broken install. Before
	// permission: loader errors often also say "cannot open".
	case has("error while loading shared libraries", "cannot open shared object",
		"shared library", "shared object", "dll was not found", "dll not found",
		"was not found", "vcruntime", "api-ms-win", "side-by-side configuration",
		"并行配置不正确", "glibc", "version `", "no such file or directory",
		"找不到指定的模块", "缺少", "libnss", "libnspr", "libgtk", "libx11.so"):
		return LaunchFailureClass{"missing_dependency",
			"Missing runtime library/dependency (stderr explicitly shows a shared library/DLL missing; the browser install is incomplete or mismatched with system libraries); reinstall/repair Edge/Chrome, switch browser kernel, or point browser.executable in config.toml at a complete install"}
	// Profile singleton lock before sandbox/permission: its
	// stderr ("Failed to create SingletonLock: File exists")
	// otherwise matches generic create/permission patterns.
	case has("singletonlock", "processsingleton", "singleton", "already running",
		"profile is in use", "profile in use", "profile is locked",
		"locked by another"):
		return LaunchFailureClass{"profile_locked",
			"The profile is held by an already-running instance (leftover mini-browser process); Lever only auto-cleans orphans it started itself, other holders trigger a temporary-profile retry; closing leftover windows restores the logged-in profile"}
	// Sandbox before generic permission (its stderr mentions
	// permissions/namespaces).
	case has("no usable sandbox", "sandbox", "namespace", "setuid", "clone()",
		"failed to move to new namespace", "zygote"):
		return LaunchFailureClass{"sandbox_failed",
			"Sandbox initialisation failed (common in containers/root/restricted environments); enable browser.no_sandbox in settings and retry (do not enable it on a normal desktop), or switch kernel"}
	// Plain filesystem/exec permission.
	case has("permission denied", "access is denied", "access denied",
		"operation not permitted", "eacces", "拒绝访问", "没有权限",
		"cannot create directory", "failed to create directory", "not writable",
		"read-only file system"):
		return LaunchFailureClass{"permission_denied",
			"Insufficient permission (stderr explicitly says permission/access denied; usually an unwritable profile/install directory or antivirus interception); check data/browser-profile permissions and antivirus interception, or switch browser kernel. This is neither enterprise policy nor a desktop-session problem"}
	case has("no space left", "disk full", "磁盘空间", "not enough space"):
		return LaunchFailureClass{"disk_full",
			"Out of disk space (profile/cache cannot be written); free disk space and retry"}
	case has("address already in use", "failed to bind", "cannot bind",
		"bind() failed", "端口被占用"):
		return LaunchFailureClass{"port_in_use",
			"Binding the local CDP port failed (port in use or blocked by the firewall); retry later, or check whether the firewall blocks the browser listening on 127.0.0.1"}
	case has("gpu process", "gpu-process", "failed to initialize gpu",
		"vulkan", "angle", "egl", "gl context"):
		return LaunchFailureClass{"gpu_failed",
			"GPU process initialisation failed (common with drivers/VM graphics); try headless mode, or add --disable-gpu to browser.extra_args and retry"}
	case has("exec format error", "not a valid win32", "不是有效的 win32",
		"wrong architecture", "cannot execute binary file", "bad cpu type"):
		return LaunchFailureClass{"bad_executable",
			"The browser executable does not match the system architecture or is corrupt (exec format/Win32 architecture error); reinstall Edge/Chrome for the right architecture, or fix browser.executable"}
	// Display: headed only. A headless run printing display
	// errors means something else (flag ignored / ozone), and
	// must not be reported as "headed needs a desktop".
	case !headless && has("cannot open display", "no display", "missing x server",
		"failed to initialize gtk", "gtk-warning", "no protocol specified",
		"ozone", "wayland", "x11"):
		return LaunchFailureClass{"no_display",
			"Headed mode has no usable desktop session (no DISPLAY/Wayland); use headless mode, or run Lever inside a desktop session"}
	case headless && has("cannot open display", "missing x server", "failed to initialize gtk"):
		return LaunchFailureClass{"no_display",
			"Headless mode still reports display errors (stderr explicitly shows display/GTK; the kernel may ignore --headless or graphics libraries are missing); switch browser kernel or check the graphics runtime libraries. This is not a headed desktop-session problem"}
	case strings.TrimSpace(stderr) == "":
		return LaunchFailureClass{"empty_stderr",
			"The process exited with empty stderr, cause unknown (possibly singleton handoff to a running instance, or killed directly by the system); confirm the browser opens manually, or switch kernel and retry"}
	default:
		return LaunchFailureClass{"unknown",
			"The cause could not be determined from stderr (see the stderr tail verbatim); confirm the browser opens manually, or switch kernel / fix browser.executable and retry"}
	}
}

// classifyLaunchFailure is the string form used in attempt
// messages; it includes the class code for machine readability.
func classifyLaunchFailure(stderr string, headless bool) string {
	c := classifyLaunchFailureDetail(stderr, headless)
	return "[" + c.Code + "] " + c.Summary
}
