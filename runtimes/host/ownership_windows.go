package harness

import (
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func ownedJobProcesses(job windows.Handle) ([]windows.Handle, error) {
	// No remaining member may create another process between enumeration and kill.
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS
	limits.BasicLimitInformation.ActiveProcessLimit = 1
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return nil, err
	}
	var ids struct {
		Assigned, Count uint32
		Processes       [1024]uintptr
	}
	if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&ids)), uint32(unsafe.Sizeof(ids)), nil); err != nil {
		return nil, fmt.Errorf("enumerate owned native processes: %w", err)
	}
	if ids.Count > uint32(len(ids.Processes)) {
		return nil, errors.New("owned native process list exceeded its cleanup bound")
	}
	handles := make([]windows.Handle, 0, ids.Count)
	for _, id := range ids.Processes[:ids.Count] {
		handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(id))
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			continue
		}
		if err != nil {
			return handles, err
		}
		handles = append(handles, handle)
	}
	return handles, nil
}

func stopOwnedJob(job windows.Handle) (result error) {
	handles, snapshotErr := ownedJobProcesses(job)
	result = snapshotErr
	defer func() {
		for _, handle := range handles {
			result = errors.Join(result, windows.CloseHandle(handle))
		}
	}()
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return errors.Join(result, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, handle := range handles {
		remaining := max(time.Until(deadline), 0)
		state, err := windows.WaitForSingleObject(handle, uint32(remaining/time.Millisecond))
		if err != nil {
			return errors.Join(result, err)
		}
		if state != windows.WAIT_OBJECT_0 {
			return errors.Join(result, errors.New("owned native process did not exit before its cleanup deadline"))
		}
	}
	return result
}

// A suspended launch closes the gap in which a child could create descendants
// before assignment to the lifetime job. Closing Brain's job handle kills the tree.
func startOwned(cmd *exec.Cmd) (func() error, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	var once sync.Once
	var stopErr error
	stop := func() error {
		once.Do(func() {
			stopErr = stopOwnedJob(job)
			stopErr = errors.Join(stopErr, windows.CloseHandle(job))
		})
		return stopErr
	}
	cmd.Cancel = stop
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED, HideWindow: true}
	if err := cmd.Start(); err != nil {
		_ = stop()
		return nil, err
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, process)
		if err == nil {
			status, _, _ := windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess").Call(uintptr(process))
			if status != 0 {
				err = windows.NTStatus(status)
			}
		}
		windows.CloseHandle(process)
	}
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		_ = stop()
		return nil, err
	}
	return stop, nil
}
