package api

import (
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/backup"
)

func TestBackups(t *testing.T) {
	c, st := newTestServerWithStore(t)
	c.login("admin", adminPassword)

	// Off: nothing to show, and nothing to take.
	if code, b := c.do("GET", "/api/backups", nil); code != 200 || b["enabled"] != false {
		t.Fatalf("off: %d %v", code, b)
	}
	if code, _ := c.do("POST", "/api/backups/snapshot", nil); code != http.StatusConflict {
		t.Fatalf("snapshot while off: %d", code)
	}

	c.srv.Snapshots = &backup.Snapshotter{DB: st, Dir: filepath.Join(t.TempDir(), "snapshots"), Every: 6 * time.Hour, Keep: 4,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	code, snap := c.do("POST", "/api/backups/snapshot", nil)
	if code != 200 || !strings.HasPrefix(snap["file"].(string), "uptimy-agent-") {
		t.Fatalf("snapshot: %d %v", code, snap)
	}
	code, b := c.do("GET", "/api/backups", nil)
	if code != 200 || b["enabled"] != true || b["every_seconds"] != float64(21600) || len(b["snapshots"].([]any)) != 1 {
		t.Fatalf("backups: %d %v", code, b)
	}

	// A read-only token sees them, but can't take one.
	_, created := c.do("POST", "/api/auth/tokens", map[string]any{"name": "Prometheus", "read_only": true})
	ro := c.withToken(created["token"].(string))
	if code, _ := ro.do("GET", "/api/backups", nil); code != 200 {
		t.Fatalf("read-only backups: %d", code)
	}
	if code, _ := ro.do("POST", "/api/backups/snapshot", nil); code != http.StatusForbidden {
		t.Fatalf("read-only snapshot: %d", code)
	}

	req, _ := http.NewRequest(http.MethodGet, c.base+"/metrics", nil)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "uptimy_agent_snapshot_last_success_timestamp_seconds 1") {
		t.Fatalf("metrics lack the snapshot time:\n%s", body)
	}
}
