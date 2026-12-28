//go:build windows

package daemon

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procContainment: see proc_unix.go. Windows implementation is a
// Job Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE (same
// sequence as internal/tools RunLimited, R04-08): create the job,
// start the child suspended so it cannot spawn children outside
// the job, assign it, then resume its primary thread. This is
// what stops a dsh.cmd -> cmd.exe -> node tree from leaving an
// orphaned Node behind when only the direct process is killed.
//
// STATUS: cross-compiled and code-reviewed only; NOT verified on
// a real Windows host (HANDOVER §8). Breakaway is not granted
// (no JOB_OBJECT_LIMIT_BREAKAWAY_OK).
type procContainment interface {
	killTree() error
	cleanup()
}

type windowsProc struct{ job windows.Handle }

func startContained(cmd *exec.Cmd) (procContainment, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	// Any failure from here must not leave a suspended or
	// uncontained process behind (fail-closed): kill it.
	abort := func(err error) (procContainment, error) {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		windows.CloseHandle(job)
		return nil, err
	}
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return abort(fmt.Errorf("OpenProcess: %w", err))
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	windows.CloseHandle(procHandle)
	if assignErr != nil {
		return abort(fmt.Errorf("AssignProcessToJobObject: %w", assignErr))
	}
	if err := resumePrimaryThread(uint32(cmd.Process.Pid)); err != nil {
		return abort(fmt.Errorf("resume child: %w", err))
	}
	return &windowsProc{job: job}, nil
}

// resumePrimaryThread finds the (single, still-suspended) primary
// thread of pid via a Toolhelp snapshot and resumes it.
func resumePrimaryThread(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Thread32First(snap, &entry); err != nil {
		return fmt.Errorf("Thread32First: %w", err)
	}
	for {
		if entry.OwnerProcessID == pid {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return fmt.Errorf("OpenThread: %w", err)
			}
			_, resumeErr := windows.ResumeThread(thread)
			windows.CloseHandle(thread)
			if resumeErr != nil {
				return fmt.Errorf("ResumeThread: %w", resumeErr)
			}
			return nil
		}
		entry.Size = uint32(unsafe.Sizeof(entry))
		if err := windows.Thread32Next(snap, &entry); err != nil {
			return fmt.Errorf("primary thread of pid %d not found: %w", pid, err)
		}
	}
}

func (p *windowsProc) killTree() error {
	return windows.TerminateJobObject(p.job, 1)
}

func (p *windowsProc) cleanup() {
	// KILL_ON_JOB_CLOSE: closing the handle terminates any
	// process still in the job (grandchildren outliving the child).
	windows.CloseHandle(p.job)
}
