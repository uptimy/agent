package api

import (
	"testing"
	"time"

	"github.com/uptimy/agent/internal/incident"
)

func TestOverallStatus(t *testing.T) {
	now := time.Now()
	open := func(sev incident.Severity) publicIncident { return publicIncident{Severity: sev} }
	resolved := publicIncident{Severity: incident.Critical, ResolvedAt: &now}
	active := []publicMaintenance{{Active: true}}

	cases := []struct {
		name        string
		anyDown     bool
		incidents   []publicIncident
		maintenance []publicMaintenance
		want        string
		anyDegraded bool
	}{
		{"nothing", false, nil, nil, "operational", false},
		{"resolved incident only", false, []publicIncident{resolved}, nil, "operational", false},
		{"monitor down", true, nil, nil, "outage", false},
		{"low incident", false, []publicIncident{open(incident.Low)}, nil, "degraded", false},
		{"high incident", false, []publicIncident{open(incident.High)}, nil, "outage", false},
		{"maintenance", false, nil, active, "maintenance", false},
		{"low incident during maintenance", false, []publicIncident{open(incident.Low)}, active, "maintenance", false},
		{"critical incident during maintenance", false, []publicIncident{open(incident.Critical)}, active, "outage", false},
		{"monitor down outside maintenance", true, nil, active, "outage", false},
		{"monitor degraded", false, nil, nil, "degraded", true},
		{"monitor degraded during maintenance", false, nil, active, "maintenance", true},
	}
	for _, c := range cases {
		if got := overallStatus(c.anyDown, c.anyDegraded, c.incidents, c.maintenance); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
