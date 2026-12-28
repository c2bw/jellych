package api

import (
	"testing"
	"time"
)

func TestIdleStopBlocksOnlyItsOwnChannel(t *testing.T) {
	now := time.Now()
	p := newPlaybackTracker(func() time.Time { return now })
	p.TouchLiveActivity("idle", now.Add(-idleStopTTL))

	stopping := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = p.stopIfStillIdle("idle", now, func(string) error {
			close(stopping)
			<-release
			return nil
		})
	}()
	<-stopping

	others := make(chan struct{})
	go func() {
		defer close(others)
		p.TouchLiveActivity("watched", now)
		p.RecordPlaying("watched", "session", now)
		p.MarkJellyfinSession("watched", "session")
		p.GetPlayingCounts(now)
	}()
	select {
	case <-others:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("stopping one channel blocked activity on another")
	}

	// Activity on the stopping channel must wait, so it cannot be overtaken.
	same := make(chan struct{}, 3)
	go func() { p.TouchLiveActivity("idle", now); same <- struct{}{} }()
	go func() { p.RecordPlaying("idle", "session", now); same <- struct{}{} }()
	go func() { p.MarkJellyfinSession("idle", "session"); same <- struct{}{} }()
	select {
	case <-same:
		t.Error("activity on a stopping channel did not wait for the stop")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	for range 3 {
		select {
		case <-same:
		case <-time.After(5 * time.Second):
			t.Fatal("activity stayed blocked after the stop finished")
		}
	}
}
