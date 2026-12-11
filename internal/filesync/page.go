package filesync

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/uptimy/agent/internal/maintenance"
	"github.com/uptimy/agent/internal/statuspage"
	"github.com/uptimy/agent/internal/store"
)

// MaintenanceEntry is a maintenance window in the file. It's matched to the
// one the file made before by its title.
type MaintenanceEntry struct {
	Title       string `yaml:"title"`
	Description string `yaml:"description"`
	Starts      string `yaml:"starts"` // RFC 3339, e.g. 2026-12-20T02:00:00Z
	Ends        string `yaml:"ends"`
	// Monitors it covers, by name; none means all monitors.
	Monitors []string `yaml:"monitors"`
	// Public shows it on the status page and leaves it out of uptime.
	Public *bool `yaml:"public"` // default true
}

func (e MaintenanceEntry) window() (maintenance.Window, error) {
	w := maintenance.Window{
		Title: e.Title, Description: e.Description, MonitorNames: e.Monitors,
		Public: e.Public == nil || *e.Public, Source: maintenance.SourceFile,
	}
	var err error
	if w.StartsAt, err = timestamp("starts", e.Starts); err != nil {
		return w, err
	}
	if w.EndsAt, err = timestamp("ends", e.Ends); err != nil {
		return w, err
	}
	return w, w.Normalize()
}

func timestamp(field, s string) (time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, fmt.Errorf("set %s", field)
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return t, fmt.Errorf("%s must be a time with its zone, e.g. 2026-12-20T02:00:00Z", field)
	}
	return t, nil
}

// StatusPageEntry is the status page in the file. With it, the file decides
// the page's settings and which monitors it shows, and the editor can't
// change them; logos and the announcement stay in the UI. Unset settings
// take their defaults.
type StatusPageEntry struct {
	Title       string               `yaml:"title"`
	Description string               `yaml:"description"`
	Enabled     *bool                `yaml:"enabled"`     // default true
	ShowEvents  *bool                `yaml:"show_events"` // default true
	AccentColor string               `yaml:"accent_color"`
	WebsiteURL  string               `yaml:"website_url"`
	Domain      string               `yaml:"domain"`
	HistoryDays int                  `yaml:"history_days"`
	Sections    []StatusSectionEntry `yaml:"sections"`
}

// StatusSectionEntry is a section and the monitors in it, in order.
type StatusSectionEntry struct {
	Name     string               `yaml:"name"`
	Monitors []StatusMonitorEntry `yaml:"monitors"`
}

// StatusMonitorEntry is a monitor on the page: its name, or a mapping with
// the name and the name the page shows.
type StatusMonitorEntry struct {
	Name  string `yaml:"name"`
	Label string `yaml:"label"`
}

// UnmarshalYAML takes a bare name too.
func (e *StatusMonitorEntry) UnmarshalYAML(unmarshal func(any) error) error {
	var name string
	if unmarshal(&name) == nil {
		e.Name = name
		return nil
	}
	type plain StatusMonitorEntry
	return unmarshal((*plain)(e))
}

func (e StatusPageEntry) settings() (statuspage.Settings, error) {
	p := statuspage.Defaults()
	if e.Title != "" {
		p.Title = e.Title
	}
	if e.Enabled != nil {
		p.Enabled = *e.Enabled
	}
	if e.ShowEvents != nil {
		p.ShowEvents = *e.ShowEvents
	}
	p.Description, p.AccentColor, p.WebsiteURL, p.Domain = e.Description, e.AccentColor, e.WebsiteURL, e.Domain
	if e.HistoryDays != 0 {
		p.HistoryDays = e.HistoryDays
	}
	p.FromFile = true
	if len(e.Sections) == 0 {
		return p, errors.New("list at least one section and its monitors")
	}
	p.Sections = make([]statuspage.Section, 0, len(e.Sections))
	for _, sec := range e.Sections {
		id, base := slug(sec.Name), slug(sec.Name)
		if len(base) > 36 {
			base = strings.TrimRight(base[:36], "-")
		}
		for i := 2; p.HasSection(id); i++ {
			id = fmt.Sprintf("%s-%d", base, i) // two sections with similar names
		}
		s := statuspage.Section{ID: id, Name: sec.Name, Monitors: []statuspage.Placed{}}
		for _, m := range sec.Monitors {
			s.Monitors = append(s.Monitors, statuspage.Placed{Name: m.Name, Label: m.Label})
		}
		p.Sections = append(p.Sections, s)
	}
	return p, p.Validate()
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// slug turns a section's name into its ID: "API & Web" is "api-web".
func slug(name string) string {
	s := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if s == "" {
		return "section"
	}
	return s
}

// MaintenanceChanges counts what syncMaintenance wrote.
type MaintenanceChanges struct{ Created, Updated, Deleted int }

// syncMaintenance makes the file's windows in the store match desired, by
// title. Windows from the UI are never touched, and the file's windows
// titled in keep (they have problems now) keep their last good settings.
func syncMaintenance(ctx context.Context, st *store.Store, desired []maintenance.Window, keep []string) (MaintenanceChanges, error) {
	var ch MaintenanceChanges
	existing, err := st.ListFileMaintenance(ctx)
	if err != nil {
		return ch, err
	}
	byTitle := map[string]maintenance.Window{}
	for _, w := range existing {
		byTitle[w.Title] = w
	}
	for _, d := range desired {
		cur, ok := byTitle[d.Title]
		delete(byTitle, d.Title)
		if !ok {
			if _, err := st.CreateMaintenance(ctx, d); err != nil {
				return ch, err
			}
			ch.Created++
			continue
		}
		if cur.Description == d.Description && cur.StartsAt.Equal(d.StartsAt) && cur.EndsAt.Equal(d.EndsAt) &&
			cur.Public == d.Public && slices.Equal(cur.MonitorNames, d.MonitorNames) {
			continue
		}
		d.ID = cur.ID
		if _, err := st.UpdateMaintenance(ctx, d); err != nil {
			return ch, err
		}
		ch.Updated++
	}
	for title, w := range byTitle {
		if slices.Contains(keep, title) {
			continue
		}
		if err := st.DeleteMaintenance(ctx, w.ID); err != nil {
			return ch, err
		}
		ch.Deleted++
	}
	return ch, nil
}
