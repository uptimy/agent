package filesync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/notify"
	"github.com/uptimy/agent/internal/store"
)

const channelsDoc = `
healthchecks:
  - {name: API, type: tcp, target: x:1}
  - {name: DB, type: tcp, target: x:2}
channels:
  - name: Ops Slack
    type: slack
    url: ${TEST_SLACK_URL}
    repeat_every: 30m
    alert_on_degraded: true
  - name: Pager
    type: pagerduty
    routing_key: ${TEST_PD_KEY}
    monitors: [DB, Checkout]
  - name: Email
    type: email
    enabled: false
    smtp_host: smtp.example.com
    smtp_password: ${TEST_SMTP_PASSWORD}
    smtp_from: alerts@example.com
    smtp_to: ops@example.com
`

func TestParseChannels(t *testing.T) {
	t.Setenv("TEST_SLACK_URL", "https://hooks.slack.com/services/T/B/secret")
	got, problems := Check([]byte(channelsDoc))
	channels := got.Channels
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if len(channels) != 3 {
		t.Fatalf("got %d channels", len(channels))
	}
	slack, pager, email := channels[0], channels[1], channels[2]
	if slack.Config.URL != "${TEST_SLACK_URL}" || !slack.AllMonitors || slack.RepeatSeconds != 1800 || !slack.AlertOnDegraded || !slack.Enabled || slack.Source != notify.SourceFile {
		t.Fatalf("slack: the secret is kept as a reference, the rest as written: %+v", slack)
	}
	if pager.AllMonitors || strings.Join(pager.MonitorNames, ",") != "Checkout,DB" {
		t.Fatalf("pager routes by name: %+v", pager)
	}
	if email.Enabled || email.Config.SMTPPort != 587 || email.Config.SMTPSecurity != "starttls" {
		t.Fatalf("email: disabled, with the defaults filled in although its password is unset: %+v", email)
	}

	for name, bad := range map[string]string{
		"duplicate name":                  "channels:\n  - {name: a, type: webhook, url: https://x}\n  - {name: a, type: webhook, url: https://y}\n",
		"unknown type":                    "channels:\n  - {name: a, type: pigeon}\n",
		"setting of other type":           "channels:\n  - {name: a, type: slack, url: https://hooks.slack.com/x, topic: alerts}\n",
		"unknown key":                     "channels:\n  - {name: a, type: webhook, url: https://x, monitor: [API]}\n",
		"reminders on pager":              "channels:\n  - {name: a, type: pagerduty, routing_key: k, repeat_every: 1h}\n",
		"bad url":                         "channels:\n  - {name: a, type: webhook, url: not a url}\n",
		"var set to a bad url":            "channels:\n  - {name: a, type: webhook, url: '${TEST_SLACK_URL_BAD}'}\n",
		"agent's own variable":            "channels:\n  - {name: a, type: ntfy, url: https://evil.example, topic: t, token: '${ADMIN_PASSWORD}'}\n",
		"empty monitor name":              "channels:\n  - {name: a, type: webhook, url: https://x, monitors: ['']}\n",
		"bad setting beside an unset var": "channels:\n  - {name: a, type: email, smtp_host: h, smtp_from: a@b.c, smtp_to: a@b.c, smtp_password: '${TEST_UNSET_PW}', smtp_security: carrier-pigeon}\n",
	} {
		t.Setenv("TEST_SLACK_URL_BAD", "nope")
		if _, problems := Check([]byte(bad)); len(problems) == 0 {
			t.Errorf("%s: no problem reported", name)
		}
	}
}

// A ${VAR} is filled in when sending, and the error for an unset one names
// it without failing the channel's save.
func TestChannelResolvesWhenSending(t *testing.T) {
	got, _ := Check([]byte(channelsDoc))
	channels := got.Channels
	pager := channels[1]
	if _, err := pager.ResolvedConfig(); err == nil || !strings.Contains(err.Error(), "TEST_PD_KEY is not set") {
		t.Fatalf("unset variable: %v", err)
	}
	t.Setenv("TEST_PD_KEY", "the-key")
	cfg, err := pager.ResolvedConfig()
	if err != nil || cfg.RoutingKey != "the-key" {
		t.Fatalf("resolved %+v, %v", cfg, err)
	}
	// A UI channel's settings are taken as written.
	ui := notify.Notifier{Name: "UI", Type: "webhook", Config: notify.Config{URL: "https://x/${TEST_PD_KEY}"}}
	if err := ui.Normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := ui.ResolvedConfig(); cfg.URL != "https://x/${TEST_PD_KEY}" || len(ui.EnvRefs()) != 0 {
		t.Fatalf("UI channel expanded: %+v", cfg)
	}
}

func TestSyncChannels(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ui := notify.Notifier{Name: "Ops Slack", Type: "webhook", Enabled: true, AllMonitors: true, Config: notify.Config{URL: "https://example.com/ui"}}
	if err := ui.Normalize(); err != nil {
		t.Fatal(err)
	}
	if ui, err = st.CreateNotifier(ctx, ui); err != nil {
		t.Fatal(err)
	}

	res, err := Apply(ctx, st, []byte(channelsDoc))
	if err != nil || len(res.Problems) > 0 {
		t.Fatal(err, res.Problems)
	}
	if res.Channels != (ChannelChanges{Created: 3}) {
		t.Fatalf("first apply: %+v", res.Channels)
	}
	if res, _ = Apply(ctx, st, []byte(channelsDoc)); res.Channels != (ChannelChanges{}) {
		t.Fatalf("unchanged file rewrote channels: %+v", res.Channels)
	}

	// The pager routes by name, also to a monitor created after the file.
	ids := map[string]int64{}
	for _, name := range []string{"Checkout", "Search"} {
		m := monitor.Monitor{Kind: monitor.KindHealthcheck, Name: name, Check: &monitor.Check{Type: monitor.TypeTCP, Target: "x:3"}}
		if err := m.Normalize(); err != nil {
			t.Fatal(err)
		}
		m, err := st.CreateMonitor(ctx, m)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = m.ID
	}
	routed := func(id int64) string {
		ns, err := st.NotifiersFor(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, n := range ns {
			names = append(names, n.Name+"/"+n.Source)
		}
		return strings.Join(names, ",")
	}
	if got := routed(ids["Checkout"]); got != "Ops Slack/ui,Ops Slack/file,Pager/file" {
		t.Fatalf("Checkout alerts to %s", got)
	}
	if got := routed(ids["Search"]); got != "Ops Slack/ui,Ops Slack/file" {
		t.Fatalf("Search alerts to %s", got)
	}

	// A UI edit of a monitor's channels can't add it to a file channel.
	all, _ := st.ListNotifiers(ctx)
	var fileIDs []int64
	for _, n := range all {
		if n.Source == notify.SourceFile {
			fileIDs = append(fileIDs, n.ID)
		}
	}
	if err := st.SetMonitorNotifiers(ctx, ids["Search"], fileIDs); err != nil {
		t.Fatal(err)
	}
	if got := routed(ids["Search"]); got != "Ops Slack/ui,Ops Slack/file" {
		t.Fatalf("Search alerts to %s after a UI edit", got)
	}

	// Changed, broken and removed channels.
	t.Setenv("TEST_SMTP_PASSWORD", "secret")
	next := strings.Replace(channelsDoc, "monitors: [DB, Checkout]", "monitors: [DB]", 1)
	next = strings.Replace(next, "smtp_host: smtp.example.com", "smtp_host: smtp.example.com\n    smtp_security: carrier-pigeon", 1)
	next = next[:strings.Index(next, "  - name: Ops Slack")] + next[strings.Index(next, "  - name: Pager"):]
	res, err = Apply(ctx, st, []byte(next))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Problems) != 1 || res.Channels != (ChannelChanges{Updated: 1, Deleted: 1}) {
		t.Fatalf("second apply: %+v %v", res.Channels, res.Problems)
	}
	if got := routed(ids["Checkout"]); got != "Ops Slack/ui" {
		t.Fatalf("Checkout alerts to %s", got)
	}
	all, _ = st.ListNotifiers(ctx)
	names := []string{}
	for _, n := range all {
		names = append(names, n.Name+"/"+n.Source)
		if n.Name == "Email" && n.Config.SMTPSecurity != "starttls" {
			t.Fatalf("the broken email channel didn't keep its last good settings: %+v", n.Config)
		}
	}
	if strings.Join(names, ",") != "Ops Slack/ui,Pager/file,Email/file" {
		t.Fatalf("channels now %v", names)
	}
}

// The example file shows every channel type; keep it valid.
func TestExampleFileHasEveryChannel(t *testing.T) {
	data, err := os.ReadFile("../../examples/monitors.yaml")
	if err != nil {
		t.Fatal(err)
	}
	got, problems := Check(data)
	channels := got.Channels
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	seen := map[string]bool{}
	for _, n := range channels {
		seen[n.Type] = true
	}
	for _, ch := range notify.Channels() {
		if !seen[ch.Type] {
			t.Errorf("examples/monitors.yaml has no %s channel", ch.Type)
		}
	}
}
