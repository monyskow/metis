//go:build windows

package metisrun

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// leftoverWait bounds the wait for killed processes to disappear.
const leftoverWait = 2 * time.Second

var (
	kernel32       = windows.NewLazySystemDLL("kernel32.dll")
	allocConsole   = kernel32.NewProc("AllocConsole")
	isProcessInJob = kernel32.NewProc("IsProcessInJob")
)

// setUp makes sure that every run ends with this process and can be asked to
// end.
func setUp() error {
	if err := joinJob(); err != nil {
		return err
	}
	return ensureConsole()
}

// joinJob puts this process into a job object that kills every process in it
// when its last handle closes. Every metis run and its DuckDB processes join
// the job at creation. This process holds the only handle and never closes
// it, so the job ends with it, also when it is killed. The job object metis
// run makes for DuckDB (cmd/metis, job_windows.go) nests in this one.
func joinJob() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("set up job object: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("join job object: %w", err)
	}
	return nil
}

// ensureConsole gives this process a console if it has none, as in a Windows
// service. CTRL+BREAK travels only through a console that the sender and
// metis run share. In a terminal the one that is there is used.
func ensureConsole() error {
	ok, _, err := allocConsole.Call()
	// Access denied means that there is a console already.
	if ok == 0 && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return fmt.Errorf("create console: %w", err)
	}
	return nil
}

// isolate puts metis run into a process group of its own, which is what
// CTRL+BREAK is sent to. It also keeps CTRL+C in a terminal away from the
// run: only metis-automation gets it and decides.
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

// inherit does nothing: the job object ends every run with this process, and
// metis run would not start with cmd.ExtraFiles, which Windows does not support.
func inherit(*exec.Cmd, *os.File) {}

// processTree is metis run and every process it started, in a job object of
// this run. The job nests in the one of this process, and the one metis run
// makes nests in it.
type processTree struct {
	pid   uint32
	metis windows.Handle
	job   windows.Handle
}

// trackProcesses puts metis run, which has just started, into the job object.
// It takes metis run far longer to start its first DuckDB, so no process is
// missed. A program of RunCommand could be faster: what it started before that
// ends with the job of this process. metis must not have been waited for, so that its id is still its own.
func trackProcesses(metis *os.Process) (*processTree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	const access = windows.SYNCHRONIZE | windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE
	process, err := windows.OpenProcess(access, false, uint32(metis.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("open process: %w", err)
	}
	tree := &processTree{pid: uint32(metis.Pid), metis: process, job: job}
	// A process that has already ended cannot join, and has nothing to track.
	if err := windows.AssignProcessToJobObject(job, process); err != nil && !tree.metisEnded() {
		tree.close()
		return nil, fmt.Errorf("join job object: %w", err)
	}
	return tree, nil
}

func (t *processTree) close() {
	_ = windows.CloseHandle(t.metis)
	_ = windows.CloseHandle(t.job)
}

func (t *processTree) metisEnded() bool {
	event, err := windows.WaitForSingleObject(t.metis, 0)
	return err == nil && event == windows.WAIT_OBJECT_0
}

// askToEnd sends CTRL+BREAK to metis run. DuckDB does not get it, because
// metis run gives it a console of its own. The error is os.ErrProcessDone when
// metis run has already ended.
func (t *processTree) askToEnd() error {
	if t.metisEnded() {
		return os.ErrProcessDone
	}
	err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, t.pid)
	if err != nil && t.metisEnded() {
		return os.ErrProcessDone
	}
	return err
}

// killLeftovers kills what a metis run that has exited left behind, and waits
// until it is gone: DuckDB holds the lock on its file until then, and the next
// run would fail on it. The job object of metis run ends DuckDB too, but
// Windows does not wait for that.
func (t *processTree) killLeftovers() error {
	defer t.close()
	if err := windows.TerminateJobObject(t.job, 1); err != nil {
		return fmt.Errorf("kill what it left behind: %w", err)
	}
	if err := t.waitUntilGone(); err != nil {
		return fmt.Errorf("wait for what it left behind: %w", err)
	}
	return nil
}

// waitUntilGone waits for every process of the killed job. The count of active
// processes in the job is no help: it leaves out a process that is still ending
// and still has its files open. A snapshot has those too.
func (t *processTree) waitUntilGone() error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	deadline := time.Now().Add(leftoverWait)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if err := t.waitIfInJob(entry.ProcessID, deadline); err != nil {
			return err
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return err
	}
	return nil
}

// waitIfInJob waits for the process pid until deadline when it belongs to the
// job of this run.
func (t *processTree) waitIfInJob(pid uint32, deadline time.Time) error {
	const access = windows.SYNCHRONIZE | windows.PROCESS_QUERY_LIMITED_INFORMATION
	process, err := windows.OpenProcess(access, false, pid)
	if err != nil {
		// Gone since the snapshot, or a process of the system or another
		// user. This process may open every one it has started.
		return nil
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var inJob int32
	if ok, _, err := isProcessInJob.Call(uintptr(process), uintptr(t.job), uintptr(unsafe.Pointer(&inJob))); ok == 0 {
		return err
	}
	if inJob == 0 {
		return nil
	}
	left := max(time.Until(deadline), 0)
	event, err := windows.WaitForSingleObject(process, uint32(left.Milliseconds()))
	if err != nil {
		return err
	}
	if event != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("process %d is still there %s after the kill", pid, leftoverWait)
	}
	return nil
}
