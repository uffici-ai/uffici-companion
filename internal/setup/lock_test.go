package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOneSetupOrUpgradeHoldsTheMachineAtATime(t *testing.T) {
	user := t.TempDir()
	first, err := AcquireMachineLock(context.Background(), user, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ProfilesRoot(user))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the profiles directory: %v, %v", info, err)
	}
	if _, err := AcquireMachineLock(context.Background(), user, 300*time.Millisecond); err == nil || !strings.Contains(err.Error(), "another uffici setup or upgrade") {
		t.Fatalf("a second holder: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		second, err := AcquireMachineLock(context.Background(), user, 5*time.Second)
		second.Release()
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	first.Release()
	if err := <-done; err != nil {
		t.Fatalf("the waiter: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ProfilesRoot(user), LockFile)); err != nil {
		t.Fatal(err)
	}
}
