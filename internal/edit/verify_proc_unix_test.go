//go:build unix

package edit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func assertPIDTerminated(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(1 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child pid %d still alive after verify timeout (kill(0) err=%v)", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestConfigureVerifyCmdCancelSafety(t *testing.T) {
	// Never signal PGID 0 when cmd.Process is nil.
	cmd := exec.CommandContext(context.Background(), "true")
	configureVerifyCmd(cmd)
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Cancel with nil Process = %v, want os.ErrProcessDone", err)
	}

	// Already-exited process group returns os.ErrProcessDone on ESRCH.
	doneCmd := exec.CommandContext(context.Background(), "true")
	configureVerifyCmd(doneCmd)
	if err := doneCmd.Run(); err != nil {
		t.Fatalf("unexpected Run error: %v", err)
	}
	if err := doneCmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Cancel after process exit = %v, want os.ErrProcessDone", err)
	}
}
