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
	prefix = "uptimy-agent-"
	suffix = ".db"
	// stamp names a snapshot by when it was taken, so names sort by age.
	stamp = "20060102T150405Z"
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
}

// Run takes a snapshot whenever the newest one is Every old (at once if
// there's none), until ctx ends. A failed attempt is retried after an hour,
// or Every if that's sooner.
func (s *Snapshotter) Run(ctx context.Context) {
	for {
		wait := time.Duration(0)
		if snaps, err := s.list(); err == nil && len(snaps) > 0 {
			wait = time.Until(snaps[0].At.Add(s.Every))
		}
		s.mu.Lock()
		if !s.errorAt.IsZero() {
			wait = max(wait, time.Until(s.errorAt.Add(min(s.Every, time.Hour))))
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if _, err := s.Take(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("taking a database snapshot", "err", err)
		}
	}
}

// Take takes a snapshot now and deletes the ones past Keep.
func (s *Snapshotter) Take(ctx context.Context) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.take(ctx)
	if err != nil {
		s.err, s.errorAt = err.Error(), time.Now()
		return Snapshot{}, err
	}
	s.err, s.errorAt = "", time.Time{}
	s.Log.Info("took a database snapshot", "file", snap.File, "size", snap.Size)
	return snap, nil
}

func (s *Snapshotter) take(ctx context.Context) (Snapshot, error) {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return Snapshot{}, err
	}
	now := time.Now().UTC()
	name := prefix + now.Format(stamp) + suffix
	path := filepath.Join(s.Dir, name)
	// Written under a temporary name, so a crash midway leaves no file that
	// looks like a snapshot.
	tmp := path + ".partial"
	_ = os.Remove(tmp)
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
	return Snapshot{File: name, Size: fi.Size(), At: now.Truncate(time.Second)}, nil
}

// Status reports the snapshots kept and the last error.
func (s *Snapshotter) Status() (Status, error) {
	if s == nil {
		return Status{Snapshots: []Snapshot{}}, nil
	}
	snaps, err := s.list()
	if err != nil {
		return Status{}, err
	}
	st := Status{Enabled: true, EverySeconds: int(s.Every.Seconds()), Keep: s.Keep, Snapshots: snaps}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != "" {
		t := s.errorAt
		st.Error, st.ErrorAt = s.err, &t
	}
	return st, nil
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
