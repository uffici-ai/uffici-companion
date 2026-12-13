//go:build !windows

package procgroup

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/testwait"
)

// start runs script in a group of its own and reaps it when it ends.
func start(t *testing.T, script string) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = Kill(cmd.Process.Pid) })
	return cmd.Process.Pid
}

func TestStopTerminatesAGroupThatListens(t *testing.T) {
	pgid := start(t, "sleep 30 & sleep 30")
	time.Sleep(100 * time.Millisecond)
	if !Alive(pgid) {
		t.Fatal("the group is not alive")
	}
	if killed := Stop(context.Background(), pgid, testwait.Eventually); killed {
		t.Errorf("a group that ends on SIGTERM was killed")
	}
	if Alive(pgid) {
		t.Errorf("the group outlived the stop")
	}
	if Stop(context.Background(), pgid, time.Second) {
		t.Errorf("stopping a gone group killed something")
	}
}

func TestStopKillsAGroupThatIgnoresTerm(t *testing.T) {
	pgid := start(t, `trap "" TERM; sleep 30 & sleep 30`)
	time.Sleep(100 * time.Millisecond)
	if killed := Stop(context.Background(), pgid, 200*time.Millisecond); !killed {
		t.Errorf("a group ignoring SIGTERM was not killed")
	}
	if Alive(pgid) {
		t.Errorf("the group outlived the kill")
	}
}

func TestAliveAndStartTime(t *testing.T) {
	if Alive(0) || Alive(-1) || Stop(context.Background(), 0, time.Second) {
		t.Errorf("a non-group reads alive")
	}
	if !Supported {
		t.Fatal("unix has process groups")
	}
	a, err := StartTime(os.Getpid())
	b, _ := StartTime(os.Getpid())
	if err != nil || a == "" || a != b {
		t.Errorf("StartTime %q %q %v", a, b, err)
	}
	if _, err := StartTime(1 << 30); err == nil {
		t.Errorf("a pid that does not exist has a start time")
	}
}
