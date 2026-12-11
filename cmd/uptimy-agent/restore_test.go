package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/backup"
	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/notify"
	"github.com/uptimy/agent/internal/store"
)

// agentWith creates a database with one monitor named name, a channel and
// a day of results, and returns its path.
func agentWith(t *testing.T, name string) (string, *store.Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "uptimy-agent.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m := monitor.Monitor{Kind: monitor.KindHealthcheck, Name: name, Check: &monitor.Check{Type: monitor.TypeTCP, Target: "x:1"}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	m, err = st.CreateMonitor(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	n := notify.Notifier{Name: "Slack", Enabled: true, AllMonitors: true, Type: "webhook", Config: notify.Config{URL: "https://example.com/hook"}}
	if err := n.Normalize(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateNotifier(ctx, n); err != nil {
		t.Fatal(err)
	}
	u, err := st.CreateUser(ctx, store.User{Username: "admin", PasswordHash: "x", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, "session-"+name, u.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for i := range 24 {
		r := monitor.Result{MonitorID: m.ID, Time: time.Now().Add(-time.Duration(i) * time.Hour), OK: true, LatencyMS: 12, Status: monitor.StatusUp}
		if err := st.InsertResult(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	return path, st
}

func snapshotOf(t *testing.T, st *store.Store, s3 *backup.S3) string {
	t.Helper()
	s := &backup.Snapshotter{DB: st, Dir: filepath.Join(t.TempDir(), "snapshots"), Every: time.Hour, Keep: 2,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), S3: s3}
	snap, err := s.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(s.Dir, snap.File)
}

// runRestore runs `uptimy-agent restore args...` against dataDir.
func runRestore(t *testing.T, dataDir string, args ...string) (int, string) {
	t.Helper()
	t.Setenv("DATA_DIR", dataDir)
	var out bytes.Buffer
	code := restore(args, &out, &out)
	return code, out.String()
}

// The agent's database as restored: same monitors, channels and history.
func checkRestored(t *testing.T, dataDir, name string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(dataDir, "uptimy-agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ms, err := st.ListMonitors(ctx)
	if err != nil || len(ms) != 1 || ms[0].Name != name {
		t.Fatalf("monitors %+v %v", ms, err)
	}
	ns, err := st.ListNotifiers(ctx)
	if err != nil || len(ns) != 1 || ns[0].Config.URL != "https://example.com/hook" {
		t.Fatalf("channels %+v %v", ns, err)
	}
	rs, err := st.RecentResults(ctx, ms[0].ID, 100)
	if err != nil || len(rs) != 24 {
		t.Fatalf("%d results %v", len(rs), err)
	}
	if u, err := st.GetUserByUsername(ctx, "admin"); err != nil {
		t.Fatalf("user: %v", err)
	} else if n, _ := st.CountUserSessions(ctx, u.ID); n != 0 && name != "current" {
		t.Fatalf("%d sessions came back with the snapshot", n)
	}
}

// The restore drill: snapshot, lose the volume, restore into an empty data
// folder, and the agent opens it with everything there.
func TestRestoreDrill(t *testing.T) {
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, nil)
	dataDir := filepath.Join(t.TempDir(), "data")
	code, out := runRestore(t, dataDir, snap)
	if code != 0 || strings.Contains(out, "previous database") {
		t.Fatalf("restore: %d %s", code, out)
	}
	checkRestored(t, dataDir, "web")
}

// The same drill through a real S3-compatible server (CI runs Versity
// Gateway): upload, then `restore latest` on a fresh volume, as the chart's
// init container does.
func TestRestoreDrillFromS3(t *testing.T) {
	endpoint := os.Getenv("AGENT_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("AGENT_TEST_S3_ENDPOINT not set")
	}
	ctx := context.Background()
	s3 := &backup.S3{Endpoint: endpoint, Bucket: "uptimy-restore-" + time.Now().Format("150405.000000000")[7:],
		Prefix: "agents/drill/", AccessKey: os.Getenv("AGENT_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("AGENT_TEST_S3_SECRET_KEY")}
	if err := s3.CreateBucket(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv("S3_ENDPOINT", endpoint)
	t.Setenv("S3_BUCKET", s3.Bucket)
	t.Setenv("S3_PREFIX", "agents/drill")
	t.Setenv("S3_ACCESS_KEY_ID", s3.AccessKey)
	t.Setenv("S3_SECRET_ACCESS_KEY", s3.SecretKey)

	// Nothing uploaded yet: a first install starts empty.
	empty := filepath.Join(t.TempDir(), "data")
	if code, out := runRestore(t, empty, "latest", "--if-empty"); code != 0 || !strings.Contains(out, "no snapshot") {
		t.Fatalf("restore with an empty bucket: %d %s", code, out)
	}
	if code, _ := runRestore(t, empty, "latest"); code != 1 {
		t.Fatalf("restore latest with an empty bucket: %d, want 1", code)
	}

	_, older := agentWith(t, "older")
	snapshotOf(t, older, s3)
	time.Sleep(2 * time.Millisecond) // snapshot names are to the millisecond
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, s3)

	dataDir := filepath.Join(t.TempDir(), "data")
	if code, out := runRestore(t, dataDir, "--if-empty", "latest"); code != 0 || !strings.Contains(out, filepath.Base(snap)) {
		t.Fatalf("restore latest: %d %s", code, out)
	}
	checkRestored(t, dataDir, "web")

	// By name, into another bucket than S3_BUCKET's.
	t.Setenv("S3_BUCKET", "elsewhere")
	byName := filepath.Join(t.TempDir(), "data")
	if code, out := runRestore(t, byName, "s3://"+s3.Bucket+"/agents/drill/"+filepath.Base(snap)); code != 0 {
		t.Fatalf("restore by name: %d %s", code, out)
	}
	checkRestored(t, byName, "web")
}

// Restoring over a database keeps that one aside, openable as it was.
func TestRestoreKeepsTheCurrentDatabase(t *testing.T) {
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, nil)
	current, cur := agentWith(t, "current")
	cur.Close()
	dataDir := filepath.Dir(current)
	litestream := filepath.Join(dataDir, ".uptimy-agent.db-litestream")
	if err := os.MkdirAll(filepath.Join(litestream, "ltx"), 0o750); err != nil {
		t.Fatal(err)
	}

	code, out := runRestore(t, dataDir, snap)
	if code != 0 {
		t.Fatalf("restore: %d %s", code, out)
	}
	checkRestored(t, dataDir, "web")
	if _, err := os.Stat(litestream); !os.IsNotExist(err) {
		t.Fatalf("Litestream's state for the old database is still there: %v", err)
	}
	aside, _ := filepath.Glob(current + ".before-restore-*")
	if len(aside) != 1 || !strings.Contains(out, aside[0]) {
		t.Fatalf("kept %v; output %s", aside, out)
	}
	old, err := store.Open(aside[0])
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if ms, _ := old.ListMonitors(context.Background()); len(ms) != 1 || ms[0].Name != "current" {
		t.Fatalf("kept database has %+v", ms)
	}
}

// --if-empty leaves an existing database alone.
func TestRestoreIfEmptyKeepsAnExistingDatabase(t *testing.T) {
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, nil)
	current, cur := agentWith(t, "current")
	cur.Close()
	code, out := runRestore(t, filepath.Dir(current), "--if-empty", snap)
	if code != 0 || !strings.Contains(out, "nothing restored") {
		t.Fatalf("restore: %d %s", code, out)
	}
	checkRestored(t, filepath.Dir(current), "current")
}

// A snapshot that isn't one this version can open changes nothing.
func TestRestoreRefusesBadSnapshots(t *testing.T) {
	_, st := agentWith(t, "web")
	newer := snapshotOf(t, st, nil)
	db, err := sql.Open("sqlite", "file:"+newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 9999"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	garbage := filepath.Join(t.TempDir(), "notes.db")
	if err := os.WriteFile(garbage, []byte(strings.Repeat("not a database ", 500)), 0o600); err != nil {
		t.Fatal(err)
	}
	other := func(version int) string {
		path := filepath.Join(t.TempDir(), "other.db")
		db, err := sql.Open("sqlite", "file:"+path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(fmt.Sprintf("CREATE TABLE x (y); PRAGMA user_version = %d", version)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	negative := snapshotOf(t, st, nil)
	if db, err := sql.Open("sqlite", "file:"+negative); err == nil {
		_, _ = db.Exec("PRAGMA user_version = -1")
		db.Close()
	}

	current, cur := agentWith(t, "current")
	cur.Close()
	dataDir := filepath.Dir(current)
	for src, want := range map[string]string{
		newer:                             "newer version",
		garbage:                           "not a readable SQLite database",
		other(0):                          "not an Uptimy Agent database",
		other(12):                         "not an Uptimy Agent database",
		negative:                          "not an Uptimy Agent database",
		filepath.Join(dataDir, "nope.db"): "no snapshot file",
	} {
		code, out := runRestore(t, dataDir, src)
		if code != 1 || !strings.Contains(out, want) {
			t.Errorf("restore %s: %d %q, want %q", filepath.Base(src), code, out, want)
		}
	}
	checkRestored(t, dataDir, "current")
	if left, _ := filepath.Glob(filepath.Join(dataDir, "*")); len(left) != 1 {
		t.Fatalf("left behind %v", left)
	}
}

func TestRestoreUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--if-empty"}, {"a", "b"}, {"--force", "a"}} {
		if code, _ := runRestore(t, t.TempDir(), args...); code != 2 {
			t.Errorf("restore %v: %d, want 2", args, code)
		}
	}
}

// A WAL left without its database (an unclean stop, then the database
// deleted to restore) is moved aside, not replayed over the snapshot.
func TestRestoreMovesAStrayWALAside(t *testing.T) {
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, nil)
	dataDir := t.TempDir()
	wal := filepath.Join(dataDir, "uptimy-agent.db-wal")
	if err := os.WriteFile(wal, []byte("frames of another database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := runRestore(t, dataDir, snap); code != 0 {
		t.Fatalf("restore: %d %s", code, out)
	}
	if _, err := os.Stat(wal); !os.IsNotExist(err) {
		t.Fatalf("the stray WAL is still next to the restored database: %v", err)
	}
	if aside, _ := filepath.Glob(filepath.Join(dataDir, "uptimy-agent.db.before-restore-*-wal")); len(aside) != 1 {
		t.Fatalf("stray WAL kept as %v", aside)
	}
	checkRestored(t, dataDir, "web")
}

// Restores in quick succession each keep the database they replaced.
func TestRestoresKeepEachReplacedDatabase(t *testing.T) {
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, nil)
	current, cur := agentWith(t, "current")
	cur.Close()
	dataDir := filepath.Dir(current)
	for range 3 {
		if code, out := runRestore(t, dataDir, snap); code != 0 {
			t.Fatalf("restore: %d %s", code, out)
		}
	}
	if aside, _ := filepath.Glob(current + ".before-restore-*[0-9]Z"); len(aside) != 3 {
		t.Fatalf("kept %v, want 3", aside)
	}
}

// A snapshot next to the database, under any name, is read before anything
// is written there.
func TestRestoreFromAFileNextToTheDatabase(t *testing.T) {
	_, st := agentWith(t, "web")
	dataDir := t.TempDir()
	src := filepath.Join(dataDir, "uptimy-agent.db.restore")
	b, err := os.ReadFile(snapshotOf(t, st, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := runRestore(t, dataDir, src); code != 0 {
		t.Fatalf("restore: %d %s", code, out)
	}
	checkRestored(t, dataDir, "web")
	if left, _ := filepath.Glob(filepath.Join(dataDir, ".uptimy-agent.db.restore-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// Two restores at the same time over a stray WAL keep both WALs.
func TestRestoresAtTheSameTimeKeepStrayWALs(t *testing.T) {
	_, st := agentWith(t, "web")
	snap := snapshotOf(t, st, nil)
	dataDir := t.TempDir()
	db := filepath.Join(dataDir, "uptimy-agent.db")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for i := range 2 {
		os.Remove(db)
		if err := os.WriteFile(db+"-wal", []byte(fmt.Sprint("wal ", i)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := backup.Restore(context.Background(), db, snap, nil, now); err != nil {
			t.Fatal(err)
		}
	}
	wals, _ := filepath.Glob(db + ".before-restore-*-wal")
	if len(wals) != 2 {
		t.Fatalf("kept WALs %v, want 2", wals)
	}
}
