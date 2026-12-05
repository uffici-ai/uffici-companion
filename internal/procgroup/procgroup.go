// Package procgroup starts a program in a process group of its own and stops
// that whole group (#3254 requirement 25): SIGTERM to the group, then SIGKILL
// to whatever of it is still alive once the grace ran out. The companion's
// reach is that group and nothing else — never a search by name or parent.
package procgroup

import (
	"context"
	"time"
)

// pollEvery is how often Stop looks whether the group is gone.
const pollEvery = 25 * time.Millisecond

// Stop ends the group pgid: SIGTERM, then SIGKILL after grace when any member
// is still alive, and waits (bounded) until none is. It reports whether the
// group had to be killed.
func Stop(ctx context.Context, pgid int, grace time.Duration) (killed bool) {
	if pgid <= 0 || !Alive(pgid) {
		return false
	}
	_ = Terminate(pgid)
	if waitGone(ctx, pgid, grace) {
		return false
	}
	_ = Kill(pgid)
	waitGone(context.Background(), pgid, 5*time.Second)
	return true
}

// waitGone polls until the group has no live member or the bound passes.
func waitGone(ctx context.Context, pgid int, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	for {
		if !Alive(pgid) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return !Alive(pgid)
		}
		time.Sleep(pollEvery)
	}
}
