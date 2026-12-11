// Package filesync loads healthchecks, heartbeats, alert channels,
// maintenance windows and the status page from YAML, so they can be managed in Git (a ConfigMap, a mounted file, or an
// env var on a PaaS). See examples/monitors.yaml for the format.
package filesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/uptimy/agent/internal/maintenance"
	"github.com/uptimy/agent/internal/managed"
	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/notify"
	"github.com/uptimy/agent/internal/schema"
	"github.com/uptimy/agent/internal/statuspage"
	"github.com/uptimy/agent/internal/store"
)

// File is the YAML document.
type File struct {
	Healthchecks []HealthcheckEntry `yaml:"healthchecks"`
	Heartbeats   []HeartbeatEntry   `yaml:"heartbeats"`
	Channels     []ChannelEntry     `yaml:"channels"`
	Maintenance  []MaintenanceEntry `yaml:"maintenance"`
	StatusPage   *StatusPageEntry   `yaml:"status_page"`
}

// common holds what both kinds share. Whether a monitor is on the status
// page, and where, is set in the status page editor, or in the file's
// status_page.
type common struct {
	Name   string `yaml:"name"`
	Paused bool   `yaml:"paused"`
}

// HealthcheckEntry is a healthcheck in YAML.
type HealthcheckEntry struct {
	common            `yaml:",inline"`
	Type              monitor.Type   `yaml:"type"`
	Target            string         `yaml:"target"`
	Interval          string         `yaml:"interval"` // e.g. 30s
	Timeout           string         `yaml:"timeout"`
	FailureThreshold  int            `yaml:"failure_threshold"`
	RecoveryThreshold int            `yaml:"recovery_threshold"`
	Config            monitor.Config `yaml:"config"`
}

// HeartbeatEntry is a heartbeat in YAML: every or cron sets the schedule.
type HeartbeatEntry struct {
	common   `yaml:",inline"`
	Every    string `yaml:"every"` // e.g. 5m
	Cron     string `yaml:"cron"`  // e.g. "0 3 * * *"
	Timezone string `yaml:"timezone"`
	Grace    string `yaml:"grace"` // e.g. 30m
	// Token pins the ping URL, e.g. so a cron job's config can be written
	// before the agent runs. Without it the agent picks one.
	Token string `yaml:"token"`
}

// ChannelEntry is an alert channel in YAML. Its settings are the channel
// type's (url, bot_token, smtp_host, …), and text settings can read
// ${VAR}s from the agent's environment, so secrets stay out of the file.
type ChannelEntry struct {
	Name    string `yaml:"name"`
	Type    string `yaml:"type"`
	Enabled *bool  `yaml:"enabled"` // default true
	// Monitors limits the channel to the monitors with these names; without
	// it, the channel alerts for every monitor.
	Monitors        []string      `yaml:"monitors"`
	RepeatEvery     string        `yaml:"repeat_every"` // e.g. 30m
	AlertOnDegraded bool          `yaml:"alert_on_degraded"`
	Settings        notify.Config `yaml:",inline"`
}

func (e ChannelEntry) notifier() (notify.Notifier, error) {
	n := notify.Notifier{
		Name: e.Name, Type: e.Type, Enabled: e.Enabled == nil || *e.Enabled, Config: e.Settings,
		MonitorNames: e.Monitors, AlertOnDegraded: e.AlertOnDegraded, Source: notify.SourceFile,
	}
	ch, ok := notify.Lookup(e.Type)
	if !ok {
		types := []string{}
		for _, c := range notify.Channels() {
			types = append(types, c.Type)
		}
		return n, fmt.Errorf("type %q isn't a channel type; use one of %s", e.Type, strings.Join(types, ", "))
	}
	// Normalize would drop them quietly; in a file they're likely typos.
	for _, k := range e.Settings.Keys() {
		if !slices.Contains(schema.Keys(ch.Fields), k) {
			return n, fmt.Errorf("%s has no setting %s", ch.Label, k)
		}
	}
	var err error
	if n.RepeatSeconds, err = seconds(e.RepeatEvery); err != nil {
		return n, fmt.Errorf("repeat_every: %w", err)
	}
	if n.RepeatSeconds != 0 && !ch.Reminders {
		return n, fmt.Errorf("%s doesn't get reminders; remove repeat_every", ch.Label)
	}
	return n, n.Normalize()
}

// Desired is a monitor as the file describes it.
type Desired = managed.Desired

// Parse decodes and validates YAML.
func Parse(data []byte) ([]Desired, error) {
	c := check(data)
	if len(c.problems) > 0 {
		return nil, c.problems[0]
	}
	return c.desired, nil
}

// Contents is what a file sets, without the entries that have problems.
type Contents struct {
	Monitors    []Desired
	Channels    []notify.Notifier
	Maintenance []maintenance.Window
	// StatusPage is nil if the file doesn't set it (or it has a problem).
	StatusPage *statuspage.Settings
}

// Check decodes and validates YAML like Parse, but reports every problem,
// for `uptimy-agent validate`.
func Check(data []byte) (Contents, []error) {
	c := check(data)
	return Contents{Monitors: c.desired, Channels: c.channels, Maintenance: c.maintenance, StatusPage: c.page}, c.problems
}

// checked is a decoded and validated file.
type checked struct {
	desired     []Desired
	channels    []notify.Notifier
	maintenance []maintenance.Window
	// page is the file's status page, if it has a valid one.
	page     *statuspage.Settings
	problems []error
	// invalid are the names of the monitors with problems,
	// invalidChannels the channels' and invalidMaintenance the windows'
	// titles.
	invalid, invalidChannels, invalidMaintenance []string
	// pageInvalid: the file has a status page, with a problem.
	pageInvalid bool
	// whole: the problems are the file's, not single entries': YAML that
	// doesn't decode, or two monitors, channels or maintenance windows with
	// one name.
	whole bool
}

func check(data []byte) checked {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelled setting is an error, not silently ignored
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return checked{problems: []error{err}, whole: true}
	}
	var c checked
	c.desired = make([]Desired, 0, len(f.Healthchecks)+len(f.Heartbeats))
	for i, e := range f.Healthchecks {
		m, err := e.monitor()
		if err != nil {
			c.problems = append(c.problems, fmt.Errorf("healthcheck %d (%s): %w", i+1, e.Name, err))
			c.invalid = append(c.invalid, strings.TrimSpace(e.Name))
			continue
		}
		c.desired = append(c.desired, Desired{Monitor: m})
	}
	for i, e := range f.Heartbeats {
		m, err := e.monitor()
		if err != nil {
			c.problems = append(c.problems, fmt.Errorf("heartbeat %d (%s): %w", i+1, e.Name, err))
			c.invalid = append(c.invalid, strings.TrimSpace(e.Name))
			continue
		}
		c.desired = append(c.desired, Desired{Monitor: m, GeneratedToken: e.Token == ""})
	}
	for i, e := range f.Channels {
		n, err := e.notifier()
		if err != nil {
			c.problems = append(c.problems, fmt.Errorf("channel %d (%s): %w", i+1, e.Name, err))
			c.invalidChannels = append(c.invalidChannels, strings.TrimSpace(e.Name))
			continue
		}
		c.channels = append(c.channels, n)
	}
	for i, e := range f.Maintenance {
		w, err := e.window()
		if err != nil {
			c.problems = append(c.problems, fmt.Errorf("maintenance %d (%s): %w", i+1, e.Title, err))
			c.invalidMaintenance = append(c.invalidMaintenance, strings.TrimSpace(e.Title))
			continue
		}
		c.maintenance = append(c.maintenance, w)
	}
	titles := map[string]bool{}
	for _, e := range f.Maintenance {
		title := strings.TrimSpace(e.Title)
		if titles[title] && title != "" {
			c.problems = append(c.problems, fmt.Errorf("two maintenance windows are titled %q; titles must be unique", title))
			c.whole = true
		}
		titles[title] = true
	}
	if f.StatusPage != nil {
		p, err := f.StatusPage.settings()
		if err != nil {
			c.problems = append(c.problems, fmt.Errorf("status_page: %w", err))
			c.pageInvalid = true
		} else {
			c.page = &p
		}
	}
	channelNames := map[string]bool{}
	for _, e := range f.Channels {
		name := strings.TrimSpace(e.Name)
		if channelNames[name] && name != "" {
			c.problems = append(c.problems, fmt.Errorf("two channels are named %q; names must be unique", name))
			c.whole = true
		}
		channelNames[name] = true
	}
	seen := map[string]bool{}
	names := make([]string, 0, len(f.Healthchecks)+len(f.Heartbeats))
	for _, e := range f.Healthchecks {
		names = append(names, strings.TrimSpace(e.Name))
	}
	for _, e := range f.Heartbeats {
		names = append(names, strings.TrimSpace(e.Name))
	}
	for _, name := range names {
		if seen[name] && name != "" {
			c.problems = append(c.problems, fmt.Errorf("two monitors are named %q; names must be unique", name))
			c.whole = true
		}
		seen[name] = true
	}
	return c
}

func (c common) monitor(kind monitor.Kind) monitor.Monitor {
	return monitor.Monitor{Kind: kind, Name: c.Name, Paused: c.Paused, Source: monitor.SourceFile}
}

func (e HealthcheckEntry) monitor() (monitor.Monitor, error) {
	m := e.common.monitor(monitor.KindHealthcheck)
	c := monitor.Check{Type: e.Type, Target: e.Target, FailureThreshold: e.FailureThreshold, RecoveryThreshold: e.RecoveryThreshold, Config: e.Config}
	var err error
	if c.IntervalSeconds, err = seconds(e.Interval); err != nil {
		return m, fmt.Errorf("interval: %w", err)
	}
	if c.TimeoutSeconds, err = seconds(e.Timeout); err != nil {
		return m, fmt.Errorf("timeout: %w", err)
	}
	m.Check = &c
	return m, m.Normalize()
}

func (e HeartbeatEntry) monitor() (monitor.Monitor, error) {
	m := e.common.monitor(monitor.KindHeartbeat)
	h := monitor.Heartbeat{Token: e.Token, Cron: e.Cron, Timezone: e.Timezone}
	if h.Token == "" {
		h.Token = monitor.NewToken()
	}
	var err error
	if h.EverySeconds, err = seconds(e.Every); err != nil {
		return m, fmt.Errorf("every: %w", err)
	}
	if h.GraceSeconds, err = seconds(e.Grace); err != nil {
		return m, fmt.Errorf("grace: %w", err)
	}
	m.Heartbeat = &h
	return m, m.Normalize()
}

func seconds(s string) (int, error) {
	if s == "" {
		return 0, nil // Normalize applies the default
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	return int(d.Seconds()), nil
}

// Sync makes the file-managed monitors in the store match desired. It runs
// at startup, before the scheduler loads monitors.
func Sync(ctx context.Context, st *store.Store, desired []Desired) (created, updated, deleted int, err error) {
	ch, err := managed.Sync(ctx, st, monitor.SourceFile, desired, managed.Options{})
	return ch.Created, ch.Updated, len(ch.Deleted), err
}

// Result is what Apply did with a monitors file.
type Result struct {
	Created, Updated, Deleted int
	// Channels is what changed in the channels, and Maintenance in the
	// maintenance windows.
	Channels    ChannelChanges
	Maintenance MaintenanceChanges
	// Held: the file as a whole couldn't be used, so nothing changed.
	Held bool
	// Problems are why it was held, or the monitors that were skipped.
	Problems []error
}

// Apply validates a monitors file and syncs the file-managed monitors to as
// much of it as is valid, so a mistake in the file never stops the agent:
//
//   - YAML that doesn't decode (a syntax error, a misspelled setting) or two
//     monitors with one name: the whole file is held back and the monitors
//     stay as the last good file left them.
//   - A monitor, channel or maintenance window with a problem is skipped:
//     if the file had it before, it keeps its last good settings (and its
//     history); if it's new, it isn't created. The rest is applied.
//   - A status page with a problem keeps the last good one. A file without
//     status_page hands the page back to the editor, as the file left it.
//
// The error is the store's.
func Apply(ctx context.Context, st *store.Store, data []byte) (Result, error) {
	c := check(data)
	if c.whole {
		return Result{Held: true, Problems: c.problems}, nil
	}
	desired := c.desired
	if len(c.invalid) > 0 {
		existing, err := st.ListMonitors(ctx)
		if err != nil {
			return Result{}, err
		}
		for _, m := range existing {
			if m.Source == monitor.SourceFile && slices.Contains(c.invalid, m.Name) {
				desired = append(desired, Desired{Monitor: m}) // unchanged
			}
		}
	}
	created, updated, deleted, err := Sync(ctx, st, desired)
	if err != nil {
		return Result{}, err
	}
	res := Result{Created: created, Updated: updated, Deleted: deleted, Problems: c.problems}
	if res.Channels, err = syncChannels(ctx, st, c.channels, c.invalidChannels); err != nil {
		return res, err
	}
	if res.Maintenance, err = syncMaintenance(ctx, st, c.maintenance, c.invalidMaintenance); err != nil {
		return res, err
	}
	if !c.pageInvalid { // an invalid page keeps the last good one
		err = st.SetFileStatusPage(ctx, c.page)
	}
	return res, err
}

// ChannelChanges counts what syncChannels wrote.
type ChannelChanges struct{ Created, Updated, Deleted int }

// syncChannels makes the file's channels in the store match desired, by
// name. Channels from the UI are never touched, and the file's channels
// named in keep (they have problems now) keep their last good settings.
func syncChannels(ctx context.Context, st *store.Store, desired []notify.Notifier, keep []string) (ChannelChanges, error) {
	var ch ChannelChanges
	existing, err := st.ListNotifiers(ctx)
	if err != nil {
		return ch, err
	}
	byName := map[string]notify.Notifier{}
	for _, n := range existing {
		if n.Source == notify.SourceFile {
			byName[n.Name] = n
		}
	}
	for _, d := range desired {
		cur, ok := byName[d.Name]
		delete(byName, d.Name)
		if !ok {
			if _, err := st.CreateNotifier(ctx, d); err != nil {
				return ch, err
			}
			ch.Created++
			continue
		}
		d.ID, d.CreatedAt = cur.ID, cur.CreatedAt
		if reflect.DeepEqual(d, cur) {
			continue
		}
		if _, err := st.UpdateNotifier(ctx, d); err != nil {
			return ch, err
		}
		ch.Updated++
	}
	for name, n := range byName {
		if slices.Contains(keep, name) {
			continue
		}
		if err := st.DeleteNotifier(ctx, n.ID); err != nil {
			return ch, err
		}
		ch.Deleted++
	}
	return ch, nil
}

// Problem is what went wrong the last time the monitors file was applied,
// for the UI.
type Problem struct {
	// File is the file's name, or MONITORS_YAML.
	File string `json:"file"`
	// Applied: the file's valid monitors were applied and Errors are the
	// ones skipped. Otherwise the file was held back and nothing changed.
	Applied bool     `json:"applied"`
	Errors  []string `json:"errors"`
}
