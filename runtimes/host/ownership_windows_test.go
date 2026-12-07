package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestOwnedStopWaitsForDescendantFileHandles(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "owned.lock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestOwnedCleanupHelper$", "brain-owned-cleanup", "parent", file)
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stop, err := startOwned(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
		_ = cmd.Wait()
	}()
	var pid uint32
	if _, err := fmt.Fscan(output, &pid); err != nil || pid == 0 {
		t.Fatalf("owned descendant did not become ready: pid=%d err=%v", pid, err)
	}
	child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(child)
	if err := os.Remove(file); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("descendant did not exclusively own its file: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	state, err := windows.WaitForSingleObject(child, 0)
	if err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("owned stop returned before descendant exit: state=%d err=%v", state, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatalf("owned stop returned before descendant released its file: %v", err)
	}
}

func TestOwnedCleanupHelper(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-3] != "brain-owned-cleanup" {
		return
	}
	mode, file := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	if mode == "child" {
		path, err := windows.UTF16PtrFromString(file)
		if err != nil {
			os.Exit(2)
		}
		handle, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.CREATE_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			os.Exit(2)
		}
		defer windows.CloseHandle(handle)
		fmt.Println("locked")
	} else if mode == "parent" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOwnedCleanupHelper$", "brain-owned-cleanup", "child", file)
		output, err := cmd.StdoutPipe()
		if err != nil {
			os.Exit(2)
		}
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
		var ready string
		if _, err := fmt.Fscan(output, &ready); err != nil || ready != "locked" {
			os.Exit(2)
		}
		fmt.Println(cmd.Process.Pid)
	} else {
		os.Exit(2)
	}
	for {
		time.Sleep(time.Hour)
	}
}
