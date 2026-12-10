// Package backup takes snapshots of the agent's database: a consistent copy
// taken while it runs, every SNAPSHOT_EVERY, keeping the newest
// SNAPSHOT_KEEP in DATA_DIR/snapshots.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Database is what a snapshot is taken from (store.Store).
type Database interface {
	// SnapshotTo writes a consistent copy of the database to a new file.
	SnapshotTo(ctx context.Context, path string) error
}

const (
	prefix  = "uptimy-agent-"
	suffix  = ".db"
	partial = ".partial"
	// stamp names a snapshot by when it was taken, to the millisecond, so
	// names sort by age and two taken in one second don't collide.
	stamp = "20060102T150405.000Z"
)

// Snapshot is one snapshot file.
type Snapshot struct {
	File string    `json:"file"`
	Size int64     `json:"size"`
	At   time.Time `json:"at"`
}

// Status is what Settings → Backups shows.
type Status struct {
	Enabled      bool       `json:"enabled"`
	EverySeconds int        `json:"every_seconds,omitempty"`
	Keep         int        `json:"keep,omitempty"`
	Snapshots    []Snapshot `json:"snapshots"` // newest first
	// Error is why the last attempt failed; empty once one succeeds.
	Error   string     `json:"error,omitempty"`
	ErrorAt *time.Time `json:"error_at,omitempty"`
}

// Snapshotter takes snapshots on a schedule. A nil one is disabled.
type Snapshotter struct {
	DB    Database
	Dir   string
	Every time.Duration
	Keep  int
	Log   *slog.Logger

	mu      sync.Mutex // one snapshot at a time; guards the fields below
	err     string
	errorAt time.Time
	// wake tells Run that a snapshot was taken by hand, so it works out
	// when the next one is due again: an hour after a failure, instead of
	// at the deadline it was sleeping until.
	wake chan struct{}
}

// retryAfter is how long after a failed attempt the next one is, at most.
var retryAfter = time.Hour

// Run takes a snapshot whenever the newest one is Every old (at once if
// there's none), until ctx ends. After a failed attempt the next one is an
// hour later, or Every if that's sooner.
func (s *Snapshotter) Run(ctx context.Context) {
	s.mu.Lock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		due := s.nextDue()
		if !time.Now().Before(due) {
			if _, err := s.take(ctx); err != nil && ctx.Err() == nil {
				s.Log.Error("taking a database snapshot", "err", err)
			}
			due = s.nextDue()
		}
		s.mu.Unlock()
		// Woken at the due time, or by a snapshot taken by hand, it checks
		// again under the lock.
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(due)):
		case <-s.wake:
		}
	}
}

// nextDue is when the next scheduled attempt is due. s.mu is held.
func (s *Snapshotter) nextDue() time.Time {
	if !s.errorAt.IsZero() {
		return s.errorAt.Add(min(s.Every, retryAfter))
	}
	snaps, err := s.list()
	if err != nil || len(snaps) == 0 {
		return time.Now()
	}
	return snaps[0].At.Add(s.Every)
}

// Take takes a snapshot now and deletes the ones past Keep.
func (s *Snapshotter) Take(ctx context.Context) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.take(ctx)
}

// kick wakes Run, if it's running and not already woken. s.mu is held.
func (s *Snapshotter) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// take takes a snapshot and records how it went. s.mu is held.
func (s *Snapshotter) take(ctx context.Context) (Snapshot, error) {
	defer s.kick()
	snap, err := s.write(ctx)
	if err != nil {
		s.err, s.errorAt = err.Error(), time.Now()
		return Snapshot{}, err
	}
	s.err, s.errorAt = "", time.Time{}
	s.Log.Info("took a database snapshot", "file", snap.File, "size", snap.Size)
	return snap, nil
}

func (s *Snapshotter) write(ctx context.Context) (Snapshot, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return Snapshot{}, err
	}
	// Left by a snapshot that was cut off (a restart midway).
	if err := s.removePartials(); err != nil {
		return Snapshot{}, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if snaps, err := s.list(); err == nil && len(snaps) > 0 && !now.After(snaps[0].At) {
		now = snaps[0].At.Add(time.Millisecond) // never the same name twice
	}
	name := prefix + now.Format(stamp) + suffix
	path := filepath.Join(s.Dir, name)
	// Written under a temporary name, so a crash midway leaves no file that
	// looks like a snapshot.
	tmp := path + partial
	if err := s.DB.SnapshotTo(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		return Snapshot{}, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return Snapshot{}, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return Snapshot{}, err
	}
	snaps, err := s.list()
	if err != nil {
		return Snapshot{}, err
	}
	for _, old := range snaps[min(s.Keep, len(snaps)):] {
		if err := os.Remove(filepath.Join(s.Dir, old.File)); err != nil {
			return Snapshot{}, fmt.Errorf("deleting an old snapshot: %w", err)
		}
	}
	return Snapshot{File: name, Size: fi.Size(), At: now}, nil
}

// removePartials deletes unfinished snapshots, and nothing else.
func (s *Snapshotter) removePartials() error {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if name := e.Name(); !e.IsDir() && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix+partial) {
			if err := os.Remove(filepath.Join(s.Dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Status reports the snapshots kept and the last error. A folder that
// can't be read is reported as the error, with no snapshots.
func (s *Snapshotter) Status() Status {
	if s == nil {
		return Status{Snapshots: []Snapshot{}}
	}
	st := Status{Enabled: true, EverySeconds: int(s.Every.Seconds()), Keep: s.Keep, Snapshots: []Snapshot{}}
	// Not held while listing: a snapshot being written doesn't hold this up.
	s.mu.Lock()
	if s.err != "" {
		t := s.errorAt
		st.Error, st.ErrorAt = s.err, &t
	}
	s.mu.Unlock()
	snaps, err := s.list()
	if err != nil {
		if st.Error == "" {
			now := time.Now()
			st.Error, st.ErrorAt = "can't read the snapshots folder: "+err.Error(), &now
		}
		return st
	}
	st.Snapshots = snaps
	return st
}

// list returns the snapshots in Dir, newest first. Other files are left
// alone.
func (s *Snapshotter) list() ([]Snapshot, error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return []Snapshot{}, nil
	}
	if err != nil {
		return nil, err
	}
	snaps := []Snapshot{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		at, err := time.Parse(stamp, strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix))
		if err != nil {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, Snapshot{File: name, Size: fi.Size(), At: at})
	}
	slices.SortFunc(snaps, func(a, b Snapshot) int { return b.At.Compare(a.At) })
	return snaps, nil
}
