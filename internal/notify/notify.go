// Package notify delivers alerts to external channels.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/uptimy/agent/internal/monitor"
	"github.com/uptimy/agent/internal/schema"
	"github.com/uptimy/agent/internal/version"
)

// Notifier is a configured alert channel.
type Notifier struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Enabled   bool      `json:"enabled"`
	Config    Config    `json:"config"`
	CreatedAt time.Time `json:"created_at"`

	// AllMonitors sends alerts for every monitor, including ones added
	// later. Otherwise only the monitors in MonitorIDs alert here.
	AllMonitors bool    `json:"all_monitors"`
	MonitorIDs  []int64 `json:"monitor_ids"`

	// RepeatSeconds reminds the channel this often while a monitor stays
	// down and nobody has acknowledged it; 0 is off. Only for channels
	// with Reminders.
	RepeatSeconds int `json:"repeat_seconds"`

	// AlertOnDegraded: the channel also hears when a monitor becomes
	// degraded and when it's back to normal (Alert.Slowness).
	AlertOnDegraded bool `json:"alert_on_degraded"`

	// Source is where the channel is defined: SourceUI, or SourceFile for
	// one from the monitors file, which the UI can't change.
	Source string `json:"source"`
	// MonitorNames limits a file channel to the monitors with these names,
	// matched when alerting, so monitors discovered or created later are
	// covered too. File channels route by name and UI channels by
	// MonitorIDs; AllMonitors is set when neither limits it.
	MonitorNames []string `json:"monitor_names"`
}

// Where a channel is defined.
const (
	SourceUI   = "ui"
	SourceFile = "file"
)

// Reminder intervals: at least every 5 minutes, at most once a day.
const (
	MinRepeat = 5 * 60
	MaxRepeat = 24 * 60 * 60
)

// Config holds channel settings: one flat set of keys shared by all
// channels; each Channel declares the keys it uses. The monitors file uses
// the same keys.
type Config struct {
	URL      string `json:"url,omitempty" yaml:"url"`             // webhook, slack, discord, teams; ntfy's server
	BotToken string `json:"bot_token,omitempty" yaml:"bot_token"` // telegram
	ChatID   string `json:"chat_id,omitempty" yaml:"chat_id"`     // telegram

	// ntfy
	Topic string `json:"topic,omitempty" yaml:"topic"`
	Token string `json:"token,omitempty" yaml:"token"` // access token, for protected topics

	// PagerDuty
	RoutingKey string `json:"routing_key,omitempty" yaml:"routing_key"` // an Events API v2 integration key

	// Email
	SMTPHost     string `json:"smtp_host,omitempty" yaml:"smtp_host"`
	SMTPPort     int    `json:"smtp_port,omitempty" yaml:"smtp_port"`
	SMTPSecurity string `json:"smtp_security,omitempty" yaml:"smtp_security"` // starttls (default), tls or none
	SMTPUsername string `json:"smtp_username,omitempty" yaml:"smtp_username"`
	SMTPPassword string `json:"smtp_password,omitempty" yaml:"smtp_password"`
	SMTPFrom     string `json:"smtp_from,omitempty" yaml:"smtp_from"`
	SMTPTo       string `json:"smtp_to,omitempty" yaml:"smtp_to"` // comma-separated
}

// Normalize validates the notifier.
func (n *Notifier) Normalize() error {
	n.Name = strings.TrimSpace(n.Name)
	if n.Name == "" {
		return errors.New("name is required")
	}
	if n.Source == "" {
		n.Source = SourceUI
	}
	if n.Source == SourceFile {
		names := []string{}
		for _, name := range n.MonitorNames {
			if name = strings.TrimSpace(name); name == "" {
				// Leaving monitors out means every monitor; an empty name
				// is a mistake, not that.
				return errors.New("monitors has an empty name")
			}
			names = append(names, name)
		}
		slices.Sort(names)
		n.MonitorNames, n.MonitorIDs = slices.Compact(names), nil
		n.AllMonitors = len(n.MonitorNames) == 0
	} else {
		n.MonitorNames = []string{}
	}
	if n.AllMonitors || n.MonitorIDs == nil {
		n.MonitorIDs = []int64{}
	}
	slices.Sort(n.MonitorIDs)
	n.MonitorIDs = slices.Compact(n.MonitorIDs)
	ch, ok := Lookup(n.Type)
	if !ok {
		return fmt.Errorf("unsupported notifier type %q", n.Type)
	}
	// Settings left over from another channel type would only confuse.
	cfg, err := n.Config.onlyKeys(schema.Keys(ch.Fields))
	if err != nil {
		return err
	}
	n.Config = cfg
	if !ch.Reminders {
		n.RepeatSeconds = 0
	}
	if n.RepeatSeconds != 0 && (n.RepeatSeconds < MinRepeat || n.RepeatSeconds > MaxRepeat) {
		return errors.New("reminders can repeat from every 5 minutes to once a day")
	}
	refs := n.EnvRefs()
	if len(refs) == 0 {
		return ch.Validate(&n.Config)
	}
	for _, name := range refs {
		if monitor.IsAgentEnv(name) {
			return fmt.Errorf("environment variable %s is reserved for the agent's own settings", name)
		}
	}
	// Settings with ${VAR}s are checked once the variables are filled in.
	// One that isn't set fails each delivery with a clear message rather
	// than the whole channel (`uptimy-agent validate` warns about it); the
	// other settings are still checked, with the field's example value in
	// place of the setting that uses it.
	resolved, err := n.Config.expand()
	if err != nil {
		if resolved, err = n.Config.withExamples(ch); err != nil {
			return err
		}
	}
	if err := ch.Validate(&resolved); err != nil {
		return fmt.Errorf("with %s filled in: %w", strings.Join(refs, ", "), err)
	}
	// Keep the defaults and clean-ups Validate made to the other settings.
	n.Config, err = n.Config.keepRefs(resolved)
	return err
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// EnvRefs returns the environment variables a file channel's settings
// reference, in order. A UI channel's settings are taken as written.
func (n Notifier) EnvRefs() []string {
	if n.Source != SourceFile {
		return nil
	}
	var names []string
	for _, v := range n.Config.strings() {
		for _, ref := range envRef.FindAllStringSubmatch(v, -1) {
			if !slices.Contains(names, ref[1]) {
				names = append(names, ref[1])
			}
		}
	}
	return names
}

// ResolvedConfig returns the settings to send with: a file channel's ${VAR}s
// filled in from the environment, which is how secrets stay out of the
// database and its snapshots.
func (n Notifier) ResolvedConfig() (Config, error) {
	if n.Source != SourceFile {
		return n.Config, nil
	}
	return n.Config.expand()
}

// fields returns the settings as a JSON object, to go over them by key.
func (c Config) fields() map[string]any {
	raw, _ := json.Marshal(c)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func configFrom(m map[string]any) (Config, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return Config{}, err
	}
	var c Config
	return c, json.Unmarshal(raw, &c)
}

// Keys returns the settings that are set, by key.
func (c Config) Keys() []string {
	keys := []string{}
	for k := range c.fields() {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// strings returns the text settings, by key.
func (c Config) strings() map[string]string {
	out := map[string]string{}
	for k, v := range c.fields() {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// expand fills in ${VAR}s. The error names the variables, never values.
func (c Config) expand() (Config, error) {
	m := c.fields()
	var err error
	for k, v := range c.strings() {
		m[k] = envRef.ReplaceAllStringFunc(v, func(ref string) string {
			name := envRef.FindStringSubmatch(ref)[1]
			val, ok := os.LookupEnv(name)
			if !ok {
				err = errors.Join(err, fmt.Errorf("environment variable %s is not set", name))
			}
			return val
		})
	}
	if err != nil {
		return Config{}, err
	}
	return configFrom(m)
}

// withExamples fills in the ${VAR}s that are set, and replaces each setting
// that uses one that isn't with its field's example value, to check the
// other settings.
func (c Config) withExamples(ch Channel) (Config, error) {
	m := c.fields()
	for k, v := range c.strings() {
		if !envRef.MatchString(v) {
			continue
		}
		unset := false
		m[k] = envRef.ReplaceAllStringFunc(v, func(ref string) string {
			val, ok := os.LookupEnv(envRef.FindStringSubmatch(ref)[1])
			unset = unset || !ok
			return val
		})
		if unset {
			m[k] = example(ch, k)
		}
	}
	return configFrom(m)
}

// example is a valid value for a channel's field: its placeholder or
// default, else any text.
func example(ch Channel, key string) string {
	for _, f := range ch.Fields {
		if f.Key != key {
			continue
		}
		if f.Placeholder != "" {
			return f.Placeholder
		}
		if d, ok := f.Default.(string); ok && d != "" {
			return d
		}
	}
	return "example"
}

// keepRefs returns resolved with the settings that hold ${VAR}s as written.
func (c Config) keepRefs(resolved Config) (Config, error) {
	m := resolved.fields()
	for k, v := range c.strings() {
		if envRef.MatchString(v) {
			m[k] = v
		}
	}
	return configFrom(m)
}

func (c Config) onlyKeys(keys []string) (Config, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return c, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return c, err
	}
	for k := range all {
		if !slices.Contains(keys, k) {
			delete(all, k)
		}
	}
	raw, _ = json.Marshal(all)
	var out Config
	return out, json.Unmarshal(raw, &out)
}

// Alert is what gets sent when a monitor changes state.
type Alert struct {
	// ID is the same on every retry of this alert, so a receiver can drop
	// the copies when a delivery it accepted is sent again (after a timeout,
	// or a restart mid-send). Zero for tests.
	ID          int64  `json:"id,omitempty"`
	MonitorID   int64  `json:"monitor_id"`
	MonitorName string `json:"monitor_name"`
	Kind        string `json:"kind"`   // "healthcheck" or "heartbeat"
	Target      string `json:"target"` // what it watches: a target, or a heartbeat's schedule
	Status      string `json:"status"` // "up", "down" or "degraded"
	// Previous is the status it changed from, on status changes.
	Previous string `json:"previous_status,omitempty"`
	// StillDegraded is set on a recovery from down that left the monitor
	// degraded: it works again, but slowly.
	StillDegraded bool      `json:"still_degraded,omitempty"`
	Message       string    `json:"message"`
	Time          time.Time `json:"time"`
	// Type is empty for a status change, AlertReminder while it stays down,
	// or AlertAcknowledged when someone takes it on. Both have status "down".
	Type string `json:"type,omitempty"`
	// DownSince is when the outage began, on reminders and acknowledgements.
	DownSince time.Time `json:"down_since,omitzero"`
	// AcknowledgedBy is who took it on.
	AcknowledgedBy string `json:"acknowledged_by,omitempty"`
	// Test is set for "Send test" from the UI.
	Test bool `json:"test,omitempty"`
}

// Slowness reports whether the alert is about performance rather than an
// outage: becoming degraded, or recovering from that. Only channels that
// alert on degraded get these.
func (a Alert) Slowness() bool {
	return a.Status == "degraded" || (a.Status == "up" && a.Previous == "degraded")
}

// Alert types besides status changes.
const (
	AlertReminder     = "reminder"
	AlertAcknowledged = "acknowledged"
)

// Title says what happened in a few words: "Checkout API is down", "Nightly
// backup missed its run due 03:00 CEST". For subjects and headings.
func (a Alert) Title() string {
	switch {
	case a.Type == AlertReminder:
		return a.MonitorName + " is still down" + a.downFor()
	case a.Type == AlertAcknowledged:
		return a.MonitorName + ": " + a.AcknowledgedBy + " is on it"
	case a.Kind == "heartbeat" && a.Message != "":
		// A heartbeat's message already reads as what happened to the job.
		return a.MonitorName + " " + a.Message
	case a.Status == "degraded":
		return a.MonitorName + " is degraded"
	case a.Status == "up" && a.Previous == "degraded":
		return a.MonitorName + " is back to normal"
	case a.Status == "up" && a.StillDegraded:
		return a.MonitorName + " is back up, but degraded"
	case a.Status == "up":
		return a.MonitorName + " is back up"
	default:
		return a.MonitorName + " is down"
	}
}

// downFor is " (for 45m)", from DownSince to Time.
func (a Alert) downFor() string {
	if a.DownSince.IsZero() || !a.Time.After(a.DownSince) {
		return ""
	}
	return " (for " + shortDuration(a.Time.Sub(a.DownSince)) + ")"
}

// shortDuration is 45m, 2h 10m or 3d 4h.
func shortDuration(d time.Duration) string {
	m := int(d.Round(time.Minute).Minutes())
	switch {
	case m < 60:
		return fmt.Sprintf("%dm", max(m, 1))
	case m < 24*60:
		if m%60 == 0 {
			return fmt.Sprintf("%dh", m/60)
		}
		return fmt.Sprintf("%dh %dm", m/60, m%60)
	default:
		h := m / 60
		if h%24 == 0 {
			return fmt.Sprintf("%dd", h/24)
		}
		return fmt.Sprintf("%dd %dh", h/24, h%24)
	}
}

// Icon is the alert's status as an emoji.
func (a Alert) Icon() string {
	switch {
	case a.Type == AlertAcknowledged:
		return "👀"
	case a.Status == "up":
		return "✅"
	case a.Status == "degraded":
		return "🟡"
	}
	return "🔴"
}

// Text renders the alert as a single human-readable line.
func (a Alert) Text() string {
	switch {
	case a.Type != "":
		return a.Icon() + " " + a.Title()
	case a.Kind == "heartbeat":
		return a.Icon() + " " + a.Title()
	case a.Status == "up" && !a.StillDegraded:
		return fmt.Sprintf("%s %s (%s)", a.Icon(), a.Title(), a.Target)
	default:
		return fmt.Sprintf("%s %s (%s): %s", a.Icon(), a.Title(), a.Target, a.Message)
	}
}

// Sender delivers alerts over HTTP.
type Sender struct {
	client *http.Client
	log    *slog.Logger
}

// NewSender returns a Sender with sensible timeouts.
func NewSender(log *slog.Logger) *Sender {
	return &Sender{client: &http.Client{Timeout: 10 * time.Second}, log: log}
}

// Send delivers one alert to one notifier.
func (s *Sender) Send(ctx context.Context, n Notifier, a Alert) error {
	ch, ok := Lookup(n.Type)
	if !ok {
		return Permanent(fmt.Errorf("unsupported notifier type %q", n.Type))
	}
	cfg, err := n.ResolvedConfig()
	if err != nil {
		return Permanent(err)
	}
	if len(n.EnvRefs()) > 0 {
		// Send what validation would accept, cleaned up and with defaults
		// (e.g. smtp_security STARTTLS → starttls), as for other channels.
		if err := ch.Validate(&cfg); err != nil {
			return Permanent(fmt.Errorf("with %s filled in: %w", strings.Join(n.EnvRefs(), ", "), err))
		}
	}
	err = ch.Send(ctx, s, cfg, a)
	if err != nil && len(n.EnvRefs()) > 0 {
		// The error is stored and shown; a receiver that echoes the URL or
		// token back mustn't put a secret from the environment there.
		err = hideEnv(err, n.secretRefs(ch))
	}
	return err
}

// secretRefs are the variables a file channel's secrets use: its password
// fields, and URLs, which often hold a token.
func (n Notifier) secretRefs(ch Channel) []string {
	values := n.Config.strings()
	var names []string
	for _, f := range ch.Fields {
		if f.Input != schema.Password && f.Key != "url" {
			continue
		}
		for _, ref := range envRef.FindAllStringSubmatch(values[f.Key], -1) {
			if !slices.Contains(names, ref[1]) {
				names = append(names, ref[1])
			}
		}
	}
	return names
}

// hideEnv leaves the receiver's answer out of err's text and replaces the
// values of these variables with their references. It still unwraps to err, for IsPermanent and RetryAfter.
func hideEnv(err error, names []string) error {
	msg := err.Error()
	// A receiver's answer may repeat the request, and a secret can be any
	// part of the URL: leave the answer out, keeping its status.
	var he *HTTPError
	if errors.As(err, &he) && he.Body != "" {
		msg = strings.Replace(msg, he.Body, "(response not shown: it may repeat a secret)", 1)
	}
	for _, name := range names {
		if v := os.Getenv(name); len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "${"+name+"}")
		}
	}
	if msg == err.Error() {
		return err
	}
	return hiddenError{msg, err}
}

type hiddenError struct {
	msg string
	err error
}

func (e hiddenError) Error() string { return e.msg }
func (e hiddenError) Unwrap() error { return e.err }

// PostJSON sends body as JSON to endpoint; for channels that call a webhook.
func (s *Sender) PostJSON(ctx context.Context, endpoint string, body any) error {
	return s.PostJSONWithHeaders(ctx, endpoint, body, nil)
}

// PostJSONWithHeaders is PostJSON with extra request headers, e.g. auth.
func (s *Sender) PostJSONWithHeaders(ctx context.Context, endpoint string, body any, headers map[string]string) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", version.UserAgent())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		// url.Error repeats the endpoint, which can hold a secret (Telegram's
		// bot token, a webhook's key); keep only the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return &HTTPError{
			Status:     resp.StatusCode,
			Body:       strings.TrimSpace(string(snippet)),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		}
	}
	return nil
}
