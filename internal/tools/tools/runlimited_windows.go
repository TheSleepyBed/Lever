package tools

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows containment via a Job Object, per design §16.1/16.4:
//
//  1. Create a job with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, so closing
//     the last job handle terminates every process in the job.
//  2. Create the child suspended (CREATE_SUSPENDED) so it cannot spawn
//     children before it is inside the job.
//  3. AssignProcessToJobObject, then resume the child's primary
//     thread (found via a Toolhelp thread snapshot, since os/exec
//     does not expose the thread handle).
//  4. killTree = TerminateJobObject; cleanup closes the job handle,
//     which reaps any survivors.
//
// Breakaway: JOB_OBJECT_LIMIT_BREAKAWAY_OK is deliberately NOT set,
// so children cannot leave the job unless created with breakaway
// flags by a process that... cannot, without BREAKAWAY_OK. A process
// already outside the job is unaffected, obviously.
//
// STATUS: cross-compiled and code-reviewed only; NOT yet verified on
// a real Windows host (design §16.1 spike #2). The suspended-create →
// assign → resume sequence and breakaway behaviour must be confirmed
// on Windows before P0 acceptance relies on them.
type windowsProc struct {
	job windows.Handle
}

func startContained(cmd *exec.Cmd) (platformProc, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("tools: RunLimited: CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("tools: RunLimited: SetInformationJobObject: %w", err)
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, fmt.Errorf("tools: RunLimited: start %s: %w", cmd.Path, err)
	}
	// From here, any failure must not leave a suspended or
	// uncontained process behind (fail-closed): kill it.
	abort := func(err error) (platformProc, error) {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		windows.CloseHandle(job)
		return nil, err
	}

	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return abort(fmt.Errorf("tools: RunLimited: OpenProcess: %w", err))
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	windows.CloseHandle(procHandle)
	if assignErr != nil {
		return abort(fmt.Errorf("tools: RunLimited: AssignProcessToJobObject: %w", assignErr))
	}
	if err := resumePrimaryThread(uint32(cmd.Process.Pid)); err != nil {
		return abort(fmt.Errorf("tools: RunLimited: resume child: %w", err))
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
	// KILL_ON_JOB_CLOSE: closing the handle terminates any process
	// still in the job (e.g. grandchildren outliving the child).
	windows.CloseHandle(p.job)
}
