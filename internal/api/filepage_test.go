package api

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/maintenance"
	"github.com/uptimy/agent/internal/statuspage"
)

// Maintenance and a status page from the monitors file are changed in the
// file, not in the UI.
func TestFileMaintenanceAndStatusPageAreReadOnly(t *testing.T) {
	ctx := context.Background()
	c, st := newTestServerWithStore(t)
	c.login("admin", adminPassword)

	w := maintenance.Window{
		Title: "Upgrade", StartsAt: time.Now().Add(-time.Minute), EndsAt: time.Now().Add(time.Hour),
		MonitorNames: []string{"DB"}, Source: maintenance.SourceFile,
	}
	if err := w.Normalize(); err != nil {
		t.Fatal(err)
	}
	w, err := st.CreateMaintenance(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/maintenance/" + strconv.FormatInt(w.ID, 10)
	body := map[string]any{"title": "Upgrade", "starts_at": w.StartsAt, "ends_at": w.EndsAt, "all_monitors": true}
	if code, _ := c.do("PUT", path, body); code != http.StatusConflict {
		t.Fatalf("update: %d", code)
	}
	if code, _ := c.do("POST", path+"/end", nil); code != http.StatusConflict {
		t.Fatalf("end: %d", code)
	}
	if code, _ := c.do("DELETE", path, nil); code != http.StatusConflict {
		t.Fatalf("delete: %d", code)
	}
	_, list := c.doList("GET", "/api/maintenance")
	if len(list) != 1 || list[0]["source"] != "file" || len(list[0]["monitor_names"].([]any)) != 1 {
		t.Fatalf("list: %v", list)
	}

	p := statuspage.Defaults()
	p.Sections[0].Monitors = []statuspage.Placed{{Name: "DB"}}
	if err := st.SetFileStatusPage(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if code, _ := c.do("PUT", "/api/status-page", map[string]any{"title": "Mine", "sections": p.Sections, "monitors": []any{}}); code != http.StatusConflict {
		t.Fatalf("save page: %d", code)
	}
	code, cfg := c.do("GET", "/api/status-page", nil)
	if code != http.StatusOK || cfg["from_file"] != true {
		t.Fatalf("page: %d %v", code, cfg)
	}
}
