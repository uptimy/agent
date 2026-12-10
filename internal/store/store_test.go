package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Upgrading past migration 7 says what it removed, once.
func TestMigrationRemoved(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:6] {
		if _, err := db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		"PRAGMA user_version = 6",
		"INSERT INTO notifiers (name, type, created_at) VALUES ('Uptimy', 'uptimy', 0), ('Ops', 'slack', 0)",
		"INSERT INTO settings (key, value) VALUES ('uptimy_heartbeat_url', 'https://heartbeats.upti.my/x')",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(st.Removed)
	if len(st.Removed) != 2 || !strings.Contains(got, `"Uptimy"`) || !strings.Contains(got, "check-in URL") || strings.Contains(got, "heartbeats.upti.my") {
		t.Fatalf("removed: %q", st.Removed)
	}
	st.Close()

	if st, err = Open(path); err != nil || len(st.Removed) != 0 {
		t.Fatalf("second start: %q %v", st.Removed, err)
	}
	st.Close()
}

// Upgrading past migration 12 gives recent results the status their check
// left, so Cloud sync still sends a down monitor's unsent results as down.
func TestMigrationFillsResultStatus(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:11] {
		if _, err := db.ExecContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UnixMilli()
	for _, q := range []string{
		"PRAGMA user_version = 11",
		"INSERT INTO monitors (id, kind, name, created_at, updated_at) VALUES (1, 'healthcheck', 'web', 0, 0)",
		fmt.Sprintf("INSERT INTO events (monitor_id, ts, status, message) VALUES (1, %d, 'up', ''), (1, %d, 'down', '')", now-60000, now-29000),
		// Before it went down; the one that took it down (saved 1s after it
		// started); one after; and one from long ago.
		fmt.Sprintf(`INSERT INTO results (monitor_id, ts, ok, latency_ms, message) VALUES
			(1, %d, 1, 5, ''), (1, %d, 0, 500, ''), (1, %d, 0, 5, ''), (1, %d, 0, 5, '')`, now-50000, now-30000, now-10000, now-3*86400000),
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.db.QueryContext(ctx, "SELECT status FROM results ORDER BY ts")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			t.Fatal(err)
		}
		got = append(got, status)
	}
	if strings.Join(got, ",") != ",up,down,down" {
		t.Fatalf("statuses %q, want none for the old one, then up, down, down", got)
	}
}
