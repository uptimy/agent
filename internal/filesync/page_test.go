package filesync

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/maintenance"
	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/statuspage"
	"github.com/uptimy/agent/internal/store"
)

const maintenanceDoc = `
healthchecks:
  - {name: API, type: tcp, target: x:1}
  - {name: DB, type: tcp, target: x:2}
maintenance:
  - title: Database upgrade
    description: Postgres 17
    starts: 2026-12-20T02:00:00Z
    ends: 2026-12-20T04:00:00+01:00
    monitors: [DB, Search]
  - title: Network work
    starts: "2026-12-21T02:00:00Z"
    ends: "2026-12-21T04:00:00Z"
    public: false
`

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func createMonitor(t *testing.T, st *store.Store, name string) monitor.Monitor {
	t.Helper()
	m := monitor.Monitor{Kind: monitor.KindHealthcheck, Name: name, Check: &monitor.Check{Type: monitor.TypeTCP, Target: "x:3"}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	m, err := st.CreateMonitor(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseMaintenance(t *testing.T) {
	got, problems := Check([]byte(maintenanceDoc))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if len(got.Maintenance) != 2 {
		t.Fatalf("windows: %+v", got.Maintenance)
	}
	db, net := got.Maintenance[0], got.Maintenance[1]
	if !db.StartsAt.Equal(time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)) || !db.EndsAt.Equal(time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("times: %v %v", db.StartsAt, db.EndsAt)
	}
	if net.Public || !net.AllMonitors || !db.Public || db.AllMonitors || strings.Join(db.MonitorNames, ",") != "DB,Search" {
		t.Fatalf("parsed: %+v %+v", db, net)
	}

	for _, bad := range []string{
		"maintenance:\n  - {title: X, starts: tomorrow, ends: 2026-12-21T04:00:00Z}",
		"maintenance:\n  - {title: X, starts: 2026-12-21T02:00:00, ends: 2026-12-21T04:00:00Z}",
		"maintenance:\n  - {title: X, ends: 2026-12-21T04:00:00Z}",
		"maintenance:\n  - {title: X, starts: 2026-12-21T04:00:00Z, ends: 2026-12-21T02:00:00Z}",
		"maintenance:\n  - {title: X, starts: 2026-12-21T02:00:00Z, ends: 2026-12-21T04:00:00Z, monitors: ['']}",
		"maintenance:\n  - {title: X, starts: 2026-12-21T02:00:00Z, ends: 2026-12-21T04:00:00Z, monitor: [A]}",
	} {
		if _, problems := Check([]byte(bad)); len(problems) == 0 {
			t.Errorf("no problem with %q", bad)
		}
	}
	dup := "maintenance:\n  - {title: X, starts: 2026-12-21T02:00:00Z, ends: 2026-12-21T04:00:00Z}\n  - {title: X, starts: 2026-12-22T02:00:00Z, ends: 2026-12-22T04:00:00Z}"
	if c := check([]byte(dup)); !c.whole {
		t.Fatal("two windows with one title should hold the file")
	}
}

func TestSyncMaintenance(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	ui := maintenance.Window{Title: "Database upgrade", StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour), AllMonitors: true}
	if err := ui.Normalize(); err != nil {
		t.Fatal(err)
	}
	ui, err := st.CreateMaintenance(ctx, ui)
	if err != nil {
		t.Fatal(err)
	}

	doc := strings.Replace(maintenanceDoc, "ends: 2026-12-20T04:00:00+01:00", "ends: 2026-12-20T03:00:00Z", 1)
	res, err := Apply(ctx, st, []byte(doc))
	if err != nil || len(res.Problems) > 0 {
		t.Fatal(err, res.Problems)
	}
	if res.Maintenance != (MaintenanceChanges{Created: 2}) {
		t.Fatalf("first apply: %+v", res.Maintenance)
	}
	if res, _ = Apply(ctx, st, []byte(doc)); res.Maintenance != (MaintenanceChanges{}) {
		t.Fatalf("unchanged file rewrote windows: %+v", res.Maintenance)
	}

	// It covers its monitors by name, also one created after the file.
	search := createMonitor(t, st, "Search")
	ws, err := st.ListFileMaintenance(ctx)
	if err != nil || len(ws) != 2 {
		t.Fatal(ws, err)
	}
	if !ws.ByName() || ws[0].Source != maintenance.SourceFile || !ws[0].Covers(search.ID) {
		t.Fatalf("file window: %+v", ws[0])
	}
	at := ws[0].StartsAt.Add(time.Minute)
	if len(ws.Covering(search.ID, at)) != 1 {
		t.Fatal("window doesn't cover Search")
	}

	// A change updates it, a problem keeps it as it was, and leaving it out
	// deletes it. The UI's window with the same title is never touched.
	changed := strings.Replace(doc, "Postgres 17", "Postgres 18", 1)
	if res, _ = Apply(ctx, st, []byte(changed)); res.Maintenance != (MaintenanceChanges{Updated: 1}) {
		t.Fatalf("change: %+v", res.Maintenance)
	}
	broken := strings.Replace(changed, "starts: 2026-12-20T02:00:00Z", "starts: soon", 1)
	broken = strings.Replace(broken, "public: false", "public: true", 1)
	res, _ = Apply(ctx, st, []byte(broken))
	if len(res.Problems) != 1 || res.Maintenance != (MaintenanceChanges{Updated: 1}) {
		t.Fatalf("broken: %+v %v", res.Maintenance, res.Problems)
	}
	if ws, _ = st.ListFileMaintenance(ctx); ws[0].Description != "Postgres 18" {
		t.Fatalf("kept: %+v", ws[0])
	}
	if res, _ = Apply(ctx, st, []byte("healthchecks: []")); res.Maintenance != (MaintenanceChanges{Deleted: 2}) {
		t.Fatalf("removed: %+v", res.Maintenance)
	}
	if got, err := st.GetMaintenance(ctx, ui.ID); err != nil || got.Source != maintenance.SourceUI {
		t.Fatalf("UI window: %+v %v", got, err)
	}
}

const statusPageDoc = `
healthchecks:
  - {name: API, type: tcp, target: x:1}
  - {name: DB, type: tcp, target: x:2}
  - {name: Worker, type: tcp, target: x:3}
status_page:
  title: Acme status
  accent_color: "#336699"
  sections:
    - name: Web & API
      monitors:
        - API
        - {name: Search, label: Site search}
    - name: Data
      monitors: [DB]
`

func TestFileStatusPage(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	res, err := Apply(ctx, st, []byte(statusPageDoc))
	if err != nil || len(res.Problems) > 0 {
		t.Fatal(err, res.Problems)
	}
	search := createMonitor(t, st, "Search") // shown once it exists
	p, err := st.StatusPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !p.FromFile || p.Title != "Acme status" || !p.Enabled || !p.ShowEvents || p.HistoryDays != 90 ||
		len(p.Sections) != 2 || p.Sections[0].ID != "web-api" || p.Sections[1].ID != "data" {
		t.Fatalf("page: %+v", p)
	}
	ms, err := st.ListMonitors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shown := []string{}
	for _, m := range statuspage.Ordered(ms) {
		if m.Public {
			shown = append(shown, m.Name+"/"+m.StatusSection+"/"+m.StatusLabel)
		}
	}
	if strings.Join(shown, " ") != "API/web-api/ Search/web-api/Site search DB/data/" {
		t.Fatalf("shown: %v", shown)
	}
	if m, err := st.GetMonitor(ctx, search.ID); err != nil || !m.Public || m.StatusLabel != "Site search" {
		t.Fatalf("GetMonitor: %+v %v", m, err)
	}

	// The editor can't change it.
	if err := st.SaveStatusPage(ctx, statuspage.Defaults(), nil); !errors.Is(err, store.ErrStatusPageFromFile) {
		t.Fatalf("editor save: %v", err)
	}

	// A problem keeps the last good page.
	broken := strings.Replace(statusPageDoc, `"#336699"`, "blue", 1)
	if res, _ = Apply(ctx, st, []byte(broken)); len(res.Problems) != 1 {
		t.Fatal(res.Problems)
	}
	if p, _ = st.StatusPage(ctx); !p.FromFile || p.AccentColor != "#336699" {
		t.Fatalf("kept: %+v", p)
	}

	// Without status_page, the editor gets it back as the file left it.
	if _, err := Apply(ctx, st, []byte("healthchecks:\n  - {name: API, type: tcp, target: x:1}\n  - {name: DB, type: tcp, target: x:2}")); err != nil {
		t.Fatal(err)
	}
	if p, _ = st.StatusPage(ctx); p.FromFile || p.Title != "Acme status" || p.Sections[0].Monitors != nil {
		t.Fatalf("handed back: %+v", p)
	}
	if m, _ := st.GetMonitor(ctx, search.ID); !m.Public || m.StatusSection != "web-api" || m.StatusLabel != "Site search" {
		t.Fatalf("Search after hand-back: %+v", m)
	}
	if err := st.SaveStatusPage(ctx, p, nil); err != nil {
		t.Fatalf("editor save: %v", err)
	}
}

func TestStatusPageProblems(t *testing.T) {
	for _, bad := range []string{
		"status_page:\n  title: X",
		"status_page:\n  sections:\n    - {name: A, monitors: [API, API]}",
		"status_page:\n  sections:\n    - {name: A, monitors: [API]}\n    - {name: B, monitors: [API]}",
		"status_page:\n  sections:\n    - {name: '', monitors: [API]}",
		"status_page:\n  history_days: 45\n  sections:\n    - {name: A, monitors: [API]}",
		"status_page:\n  sections:\n    - {name: A, monitors: [{label: X}]}",
	} {
		if _, problems := Check([]byte(bad)); len(problems) == 0 {
			t.Errorf("no problem with %q", bad)
		}
	}
	got, _ := Check([]byte("status_page:\n  sections:\n    - {name: Web, monitors: [A]}\n    - {name: web!, monitors: [B]}"))
	if got.StatusPage == nil || got.StatusPage.Sections[1].ID != "web-2" {
		t.Fatalf("similar names: %+v", got.StatusPage)
	}
}
