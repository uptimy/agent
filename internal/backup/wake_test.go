package backup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// flakyDB writes a small file, or fails while failing is set.
type flakyDB struct{ failing atomic.Bool }

func (d *flakyDB) SnapshotTo(_ context.Context, path string) error {
	if d.failing.Load() {
		return errors.New("disk full")
	}
	return os.WriteFile(path, []byte("snapshot"), 0o600)
}

// A snapshot by hand that fails while Run sleeps on a long Every is retried
// after retryAfter, not at the deadline Run was sleeping until.
func TestFailedManualSnapshotIsRetriedSoon(t *testing.T) {
	old := retryAfter
	retryAfter = 100 * time.Millisecond
	t.Cleanup(func() { retryAfter = old })

	db := &flakyDB{}
	s := &Snapshotter{DB: db, Dir: t.TempDir(), Every: 6 * time.Hour, Keep: 4, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })                            // before retryAfter is put back
	waitFor(t, func() bool { return len(s.Status().Snapshots) == 1 }) // the first one, at startup

	db.failing.Store(true)
	time.Sleep(5 * time.Millisecond) // a later name than the first
	if _, err := s.Take(ctx); err == nil {
		t.Fatal("the manual snapshot should have failed")
	}
	db.failing.Store(false)
	waitFor(t, func() bool { st := s.Status(); return len(st.Snapshots) == 2 && st.Error == "" })
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
