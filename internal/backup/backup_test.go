package backup_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/backup"
	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/store"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, _ := newStoreAt(t)
	return st
}

func newStoreAt(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "uptimy-agent.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func snapshotter(st *store.Store, dir string) *backup.Snapshotter {
	return &backup.Snapshotter{DB: st, Dir: dir, Every: time.Hour, Keep: 2, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// A snapshot is a complete database at the same schema version, which the
// agent opens as it is.
func TestSnapshotIsACompleteDatabase(t *testing.T) {
	ctx := context.Background()
	st, original := newStoreAt(t)
	m := monitor.Monitor{Kind: monitor.KindHealthcheck, Name: "web", Check: &monitor.Check{Type: monitor.TypeTCP, Target: "x:1"}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "snapshots")
	snap, err := snapshotter(st, dir).Take(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, snap.File)
	if fi, err := os.Stat(path); err != nil || fi.Size() != snap.Size {
		t.Fatalf("snapshot file %v %v", fi, err)
	}
	if want, got := schemaVersion(t, original), schemaVersion(t, path); got != want || got == 0 {
		t.Fatalf("snapshot schema %d, want %d", got, want)
	}
	copied, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	ms, err := copied.ListMonitors(ctx)
	if err != nil || len(ms) != 1 || ms[0].Name != "web" {
		t.Fatalf("monitors in the snapshot: %+v %v", ms, err)
	}
}

func schemaVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Only the newest Keep snapshots stay; other files in the folder are left
// alone.
func TestKeepsTheNewest(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "snapshots")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"uptimy-agent-20260101T000000Z.db", "uptimy-agent-20260102T000000Z.db", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := snapshotter(newStore(t), dir)
	snap, err := s.Take(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.Status()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Snapshots) != 2 || st.Snapshots[0].File != snap.File || st.Snapshots[1].File != "uptimy-agent-20260102T000000Z.db" {
		t.Fatalf("kept %+v", st.Snapshots)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatalf("another file was deleted: %v", err)
	}
}

// A failure is reported until a snapshot succeeds.
func TestFailureIsReported(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	blocker := filepath.Join(parent, "snapshots")
	if err := os.WriteFile(blocker, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := snapshotter(newStore(t), blocker)
	if _, err := s.Take(ctx); err == nil {
		t.Fatal("took a snapshot into a file")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	st, _ := s.Status()
	if st.Error == "" || st.ErrorAt == nil {
		t.Fatalf("failure not reported: %+v", st)
	}
	if _, err := s.Take(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Status(); st.Error != "" || len(st.Snapshots) != 1 {
		t.Fatalf("after a good snapshot: %+v", st)
	}
}

// Run takes the first snapshot at once, then waits for Every.
func TestRunWaitsForEvery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := filepath.Join(t.TempDir(), "snapshots")
	s := snapshotter(newStore(t), dir)
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := s.Status()
		if len(st.Snapshots) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no first snapshot")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if st, _ := s.Status(); len(st.Snapshots) != 1 {
		t.Fatalf("took another before Every: %+v", st.Snapshots)
	}
	cancel()
	<-done
}

// A disabled snapshotter reports itself off.
func TestDisabled(t *testing.T) {
	var s *backup.Snapshotter
	st, err := s.Status()
	if err != nil || st.Enabled || st.Snapshots == nil {
		t.Fatalf("%+v %v", st, err)
	}
}
