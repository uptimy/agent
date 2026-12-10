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
	// uploaded marks a snapshot that's in the bucket: a file next to it
	// naming where it went, so it survives a restart and a snapshot isn't
	// taken as uploaded after a move to another bucket.
	uploaded = ".uploaded"
	// stamp names a snapshot by when it was taken, to the millisecond, so
	// names sort by age and two taken in one second don't collide.
	stamp = "20060102T150405.000Z"
)

// Snapshot is one snapshot file.
type Snapshot struct {
	File string    `json:"file"`
	Size int64     `json:"size"`
	At   time.Time `json:"at"`
	// Uploaded is whether it's in the bucket (only with S3).
	Uploaded bool `json:"uploaded"`
}

// Status is what Settings → Backups shows.
type Status struct {
	Enabled      bool `json:"enabled"`
	EverySeconds int  `json:"every_seconds,omitempty"`
	Keep         int  `json:"keep,omitempty"`
	// UploadTo is where snapshots are uploaded, s3://bucket/prefix; empty
	// without S3.
	UploadTo  string     `json:"upload_to,omitempty"`
	Snapshots []Snapshot `json:"snapshots"` // newest first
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
	// S3 uploads each snapshot; nil keeps them local only.
	S3 *S3

	run     sync.Mutex // one snapshot or upload at a time
	mu      sync.Mutex // guards the fields below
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
// there's none), and with S3 uploads it, until ctx ends. After a failed
// attempt the next one is an hour later, or Every if that's sooner; a
// failed upload is retried then, without a new snapshot if the newest is
// still recent.
func (s *Snapshotter) Run(ctx context.Context) {
	s.mu.Lock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	s.mu.Unlock()
	for {
		s.run.Lock()
		due := s.nextDue()
		if !time.Now().Before(due) {
			s.scheduled(ctx)
			due = s.nextDue()
		}
		s.run.Unlock()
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

// scheduled takes the snapshot that's due, or retries the last attempt
// that failed: the upload of the newest, if only that is missing, or else
// a new snapshot. s.run is held.
func (s *Snapshotter) scheduled(ctx context.Context) {
	snaps, err := s.list()
	recent := err == nil && len(snaps) > 0 && time.Now().Before(snaps[0].At.Add(s.Every))
	if recent && s.S3 != nil && !snaps[0].Uploaded {
		err := s.upload(ctx, snaps[0])
		s.record(err)
		if err != nil && ctx.Err() == nil {
			s.Log.Error("uploading a database snapshot", "err", err)
		}
		return
	}
	s.mu.Lock()
	failed := !s.errorAt.IsZero()
	s.mu.Unlock()
	if recent && !failed {
		return // due only because Run was woken
	}
	if _, err := s.take(ctx); err != nil && ctx.Err() == nil {
		s.Log.Error("taking a database snapshot", "err", err)
	}
}

// nextDue is when the next scheduled attempt is due. s.run is held.
func (s *Snapshotter) nextDue() time.Time {
	s.mu.Lock()
	errorAt := s.errorAt
	s.mu.Unlock()
	if !errorAt.IsZero() {
		return errorAt.Add(min(s.Every, retryAfter))
	}
	snaps, err := s.list()
	if err != nil || len(snaps) == 0 || s.S3 != nil && !snaps[0].Uploaded {
		return time.Now()
	}
	return snaps[0].At.Add(s.Every)
}

// Take takes a snapshot now (and uploads it), and deletes the ones past
// Keep.
func (s *Snapshotter) Take(ctx context.Context) (Snapshot, error) {
	s.run.Lock()
	defer s.run.Unlock()
	return s.take(ctx)
}

// take takes a snapshot, uploads it with S3, and records how that went.
// s.run is held. A snapshot whose upload failed is still kept and returned.
func (s *Snapshotter) take(ctx context.Context) (Snapshot, error) {
	snap, err := s.write(ctx)
	if err != nil {
		s.record(err)
		return Snapshot{}, err
	}
	s.Log.Info("took a database snapshot", "file", snap.File, "size", snap.Size)
	if s.S3 != nil {
		err = s.upload(ctx, snap)
		snap.Uploaded = err == nil
	}
	s.record(err)
	return snap, err
}

// upload puts a snapshot in the bucket and marks it uploaded.
func (s *Snapshotter) upload(ctx context.Context, snap Snapshot) error {
	path := filepath.Join(s.Dir, snap.File)
	if err := s.S3.Upload(ctx, s.S3.Key(snap.File), path); err != nil {
		return fmt.Errorf("uploading %s: %w", snap.File, err)
	}
	if err := os.WriteFile(path+uploaded, []byte(s.destination(snap.File)), 0o600); err != nil {
		return err
	}
	s.Log.Info("uploaded a database snapshot", "file", snap.File, "to", s.uploadTo())
	return nil
}

// record keeps the outcome of the last attempt for Status, and wakes Run
// to work out when the next one is due.
func (s *Snapshotter) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	if err != nil {
		s.err, s.errorAt = err.Error(), time.Now()
		return
	}
	s.err, s.errorAt = "", time.Time{}
}

// destination is where a snapshot file goes in the bucket, endpoint included.
func (s *Snapshotter) destination(file string) string {
	return strings.TrimRight(s.S3.Endpoint, "/") + "/" + s.S3.Bucket + "/" + s.S3.Key(file)
}

// uploadedTo tells whether a snapshot's marker names the current bucket.
func (s *Snapshotter) uploadedTo(file string) bool {
	if s.S3 == nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(s.Dir, file+uploaded)) //nolint:gosec // G304: a marker in the snapshot folder
	return err == nil && string(b) == s.destination(file)
}

func (s *Snapshotter) uploadTo() string {
	if s.S3 == nil {
		return ""
	}
	return "s3://" + s.S3.Bucket + "/" + s.S3.Prefix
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
		_ = os.Remove(filepath.Join(s.Dir, old.File+uploaded))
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
	st := Status{Enabled: true, EverySeconds: int(s.Every.Seconds()), Keep: s.Keep, UploadTo: s.uploadTo(), Snapshots: []Snapshot{}}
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
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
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
		snaps = append(snaps, Snapshot{File: name, Size: fi.Size(), At: at, Uploaded: names[name+uploaded] && s.uploadedTo(name)})
	}
	slices.SortFunc(snaps, func(a, b Snapshot) int { return b.At.Compare(a.At) })
	return snaps, nil
}
