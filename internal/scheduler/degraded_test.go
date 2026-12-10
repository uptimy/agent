package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/maintenance"
	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/notify"
)

func TestNextStatus(t *testing.T) {
	const (
		ok   = "ok"
		slow = "slow"
		fail = "fail"
	)
	c := monitor.Check{FailureThreshold: 2, RecoveryThreshold: 2}
	cases := []struct {
		name   string
		from   monitor.Status
		checks []string
		want   []monitor.Status
	}{
		{"pending: first good check is up", monitor.StatusPending, []string{ok}, []monitor.Status{monitor.StatusUp}},
		{"pending: a slow first check is up until the threshold", monitor.StatusPending, []string{slow, slow},
			[]monitor.Status{monitor.StatusUp, monitor.StatusDegraded}},
		{"up: slow checks need the failure threshold", monitor.StatusUp, []string{slow, ok, slow, slow},
			[]monitor.Status{monitor.StatusUp, monitor.StatusUp, monitor.StatusUp, monitor.StatusDegraded}},
		{"degraded: fast checks need the recovery threshold", monitor.StatusDegraded, []string{ok, slow, ok, ok},
			[]monitor.Status{monitor.StatusDegraded, monitor.StatusDegraded, monitor.StatusDegraded, monitor.StatusUp}},
		{"degraded: failures make it down", monitor.StatusDegraded, []string{fail, fail},
			[]monitor.Status{monitor.StatusDegraded, monitor.StatusDown}},
		{"down: recovers to degraded when the last check is slow", monitor.StatusDown, []string{ok, slow},
			[]monitor.Status{monitor.StatusDown, monitor.StatusDegraded}},
		{"down: recovers to up when the last check is fast", monitor.StatusDown, []string{slow, ok},
			[]monitor.Status{monitor.StatusDown, monitor.StatusUp}},
	}
	for _, tc := range cases {
		r := &healthcheckRunner{}
		cur := tc.from
		var got []monitor.Status
		for _, ch := range tc.checks {
			cur = nextStatus(r, c, cur, ch != fail, ch == slow)
			got = append(got, cur)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestChangedAlerts(t *testing.T) {
	cases := []struct {
		prev, next monitor.Status
		record     bool
		alerts     []monitor.Status
	}{
		{monitor.StatusPending, monitor.StatusUp, true, nil},
		{monitor.StatusUp, monitor.StatusUp, false, nil},
		{monitor.StatusUp, monitor.StatusDown, true, []monitor.Status{monitor.StatusDown}},
		{monitor.StatusDegraded, monitor.StatusDown, true, []monitor.Status{monitor.StatusDown}},
		{monitor.StatusDown, monitor.StatusUp, true, []monitor.Status{monitor.StatusUp}},
		{monitor.StatusDown, monitor.StatusDegraded, true, []monitor.Status{monitor.StatusUp, monitor.StatusDegraded}},
		{monitor.StatusUp, monitor.StatusDegraded, true, []monitor.Status{monitor.StatusDegraded}},
		{monitor.StatusPending, monitor.StatusDegraded, true, []monitor.Status{monitor.StatusDegraded}},
		{monitor.StatusDegraded, monitor.StatusUp, true, []monitor.Status{monitor.StatusUp}},
		{monitor.StatusDown, monitor.StatusPaused, true, nil},
	}
	for _, tc := range cases {
		record, alerts := changed(tc.prev, tc.next)
		if record != tc.record || !slices.Equal(alerts, tc.alerts) {
			t.Errorf("%s → %s: got %v %v, want %v %v", tc.prev, tc.next, record, alerts, tc.record, tc.alerts)
		}
	}
}

// A slow target becomes degraded: only the channel that alerts on degraded
// hears it, and hears it's back to normal. Every channel hears an outage,
// and a recovery that leaves it degraded is "back up, but degraded".
func TestDegradedAlertsOnlyChannelsThatWantThem(t *testing.T) {
	var mode atomic.Value // "ok", "slow", "down"
	mode.Store("ok")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case "slow":
			time.Sleep(150 * time.Millisecond)
		case "down":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer target.Close()

	f := newFixture(t) // its "sink" channel doesn't alert on degraded
	slowAlerts := make(chan notify.Alert, 10)
	slowSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a notify.Alert
		json.NewDecoder(r.Body).Decode(&a)
		slowAlerts <- a
	}))
	defer slowSink.Close()
	if _, err := f.store.CreateNotifier(context.Background(), notify.Notifier{Name: "slow", Type: "webhook", Enabled: true,
		AllMonitors: true, AlertOnDegraded: true, Config: notify.Config{URL: slowSink.URL}}); err != nil {
		t.Fatal(err)
	}

	m := monitor.Monitor{Kind: monitor.KindHealthcheck, Name: "web", Check: &monitor.Check{
		Type: monitor.TypeHTTP, Target: target.URL, IntervalSeconds: 3600, FailureThreshold: 1,
		Config: monitor.Config{DegradedLatencyMS: 100},
	}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	m = f.create(t, m)
	status := func(want monitor.Status) func() bool {
		return func() bool { return f.sched.Status(m) == want }
	}
	slowAlert := func() notify.Alert {
		t.Helper()
		select {
		case a := <-slowAlerts:
			return a
		case <-time.After(10 * time.Second):
			t.Fatal("no alert on the degraded channel")
			return notify.Alert{}
		}
	}
	quiet := func(ch chan notify.Alert, name string) {
		t.Helper()
		select {
		case a := <-ch:
			t.Fatalf("%s: unexpected alert %+v", name, a)
		case <-time.After(300 * time.Millisecond):
		}
	}
	eventually(t, "up", status(monitor.StatusUp))

	mode.Store("slow")
	f.sched.CheckNow(m.ID)
	eventually(t, "degraded", status(monitor.StatusDegraded))
	if a := slowAlert(); a.Status != "degraded" || a.Previous != "up" || a.Title() != "web is degraded" {
		t.Fatalf("degraded alert: %+v", a)
	}
	quiet(f.alerts, "sink")

	mode.Store("ok")
	f.sched.CheckNow(m.ID)
	eventually(t, "up", status(monitor.StatusUp))
	if a := slowAlert(); a.Status != "up" || a.Title() != "web is back to normal" {
		t.Fatalf("back to normal: %+v", a)
	}
	quiet(f.alerts, "sink")

	mode.Store("down")
	f.sched.CheckNow(m.ID)
	eventually(t, "down", status(monitor.StatusDown))
	if a := f.alert(t); a.Status != "down" {
		t.Fatalf("sink down: %+v", a)
	}
	if a := slowAlert(); a.Status != "down" {
		t.Fatalf("slow channel down: %+v", a)
	}

	mode.Store("slow")
	f.sched.CheckNow(m.ID)
	eventually(t, "degraded", status(monitor.StatusDegraded))
	if a := f.alert(t); a.Status != "up" || !a.StillDegraded || a.Title() != "web is back up, but degraded" {
		t.Fatalf("sink recovery: %+v", a)
	}
	quiet(f.alerts, "sink")
	if a := slowAlert(); a.Status != "up" || !a.StillDegraded {
		t.Fatalf("slow channel recovery: %+v", a)
	}
	if a := slowAlert(); a.Status != "degraded" || a.Previous != "down" {
		t.Fatalf("slow channel still degraded: %+v", a)
	}
}

// A degraded alert during maintenance is held like a down one: dropped if
// it's back to normal before the window ends, sent if it's still degraded.
func TestMaintenanceHoldsDegradedAlerts(t *testing.T) {
	ctx := context.Background()
	var slow atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			time.Sleep(150 * time.Millisecond)
		}
	}))
	defer target.Close()

	f := newFixture(t)
	n, err := f.store.ListNotifiers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n[0].AlertOnDegraded = true
	if _, err := f.store.UpdateNotifier(ctx, n[0]); err != nil {
		t.Fatal(err)
	}
	m := monitor.Monitor{Kind: monitor.KindHealthcheck, Name: "web", Check: &monitor.Check{
		Type: monitor.TypeHTTP, Target: target.URL, IntervalSeconds: 3600, FailureThreshold: 1,
		Config: monitor.Config{DegradedLatencyMS: 100},
	}}
	if err := m.Normalize(); err != nil {
		t.Fatal(err)
	}
	m = f.create(t, m)
	status := func(want monitor.Status) func() bool {
		return func() bool { return f.sched.Status(m) == want }
	}
	eventually(t, "up", status(monitor.StatusUp))

	w, err := f.store.CreateMaintenance(ctx, maintenance.Window{
		Title: "Upgrade", StartsAt: time.Now().Add(-time.Minute), EndsAt: time.Now().Add(time.Hour), MonitorIDs: []int64{m.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.sched.ReloadMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	for _, s := range []bool{true, false, true} {
		slow.Store(s)
		f.sched.CheckNow(m.ID)
		want := monitor.StatusUp
		if s {
			want = monitor.StatusDegraded
		}
		eventually(t, string(want), status(want))
	}
	// The status changes before its event and alert are stored (together).
	eventually(t, "the last degraded alert held", func() bool {
		events, err := f.store.ListEvents(ctx, m.ID, 10)
		return err == nil && len(events) == 4
	})
	select {
	case a := <-f.alerts:
		t.Fatalf("alerted during maintenance: %+v", a)
	case <-time.After(300 * time.Millisecond):
	}

	w.EndsAt = time.Now()
	if _, err := f.store.UpdateMaintenance(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := f.sched.ReloadMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	if a := f.alert(t); a.Status != "degraded" || a.Message != "still degraded after maintenance" {
		t.Fatalf("held alert: %+v", a)
	}
	select {
	case a := <-f.alerts:
		t.Fatalf("the first degraded alert should be dropped: %+v", a)
	case <-time.After(300 * time.Millisecond):
	}
}
