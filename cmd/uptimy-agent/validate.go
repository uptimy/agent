package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/uptimy/agent/internal/filesync"
	"github.com/uptimy/agent/internal/monitor"
)

// validate checks a monitors file (monitors and alert channels) without
// starting the agent, for CI:
//
//	uptimy-agent validate monitors.yaml
//	uptimy-agent validate --strict-env --format json monitors.yaml
//	helm template … | yq '.data["monitors.yaml"]' | uptimy-agent validate -
//
// With no file it checks MONITORS_YAML or MONITORS_FILE, as the agent would
// load them. It exits 0 when the file is valid, 1 when it isn't, and 2 on
// wrong usage.
func validate(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	strictEnv := fs.Bool("strict-env", false, "fail when a ${VAR} a monitor or channel uses isn't set (by default a warning, since CI rarely has the secrets)")
	format := fs.String("format", "text", "text or json")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: uptimy-agent validate [--strict-env] [--format text|json] [file | -]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 1 || (*format != "text" && *format != "json") {
		fs.Usage()
		return 2
	}

	name, data, err := readMonitorsFile(fs.Arg(0), stdin)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	got, problems := filesync.Check(data)
	monitors, channels := got.Monitors, got.Channels
	report := validationReport{File: name, Errors: []string{}, Warnings: []string{}}
	for _, p := range problems {
		report.Errors = append(report.Errors, p.Error())
	}
	for _, d := range monitors {
		switch d.Kind {
		case monitor.KindHealthcheck:
			report.Healthchecks++
			var envProblems []string
			for _, v := range d.Check.EnvRefs() {
				if _, ok := os.LookupEnv(v); !ok {
					envProblems = append(envProblems, fmt.Sprintf("%s: environment variable %s isn't set here; the agent needs it", d.Name, v))
				}
			}
			if len(envProblems) == 0 && len(d.Check.EnvRefs()) > 0 {
				// Set, but maybe not to a URL: the agent would fail the check.
				if _, err := d.Check.ResolvedTarget(); err != nil {
					envProblems = append(envProblems, fmt.Sprintf("%s: %v", d.Name, err))
				}
			}
			if *strictEnv {
				report.Errors = append(report.Errors, envProblems...)
			} else {
				report.Warnings = append(report.Warnings, envProblems...)
			}
		case monitor.KindHeartbeat:
			report.Heartbeats++
		}
	}
	names := map[string]bool{}
	for _, d := range monitors {
		names[d.Name] = true
	}
	for _, n := range channels {
		report.Channels++
		var envProblems []string
		for _, v := range n.EnvRefs() {
			if _, ok := os.LookupEnv(v); !ok {
				envProblems = append(envProblems, fmt.Sprintf("channel %s: environment variable %s isn't set here; the agent needs it", n.Name, v))
			}
		}
		if *strictEnv {
			report.Errors = append(report.Errors, envProblems...)
		} else {
			report.Warnings = append(report.Warnings, envProblems...)
		}
		for _, name := range n.MonitorNames {
			if !names[name] {
				report.Warnings = append(report.Warnings, fmt.Sprintf("channel %s: no monitor in this file is named %q; it alerts for it only if the agent has one by that name (from the UI or Kubernetes)", n.Name, name))
			}
		}
	}
	for _, w := range got.Maintenance {
		report.Maintenance++
		for _, name := range w.MonitorNames {
			if !names[name] {
				report.Warnings = append(report.Warnings, fmt.Sprintf("maintenance %s: no monitor in this file is named %q; it covers it only if the agent has one by that name (from the UI or Kubernetes)", w.Title, name))
			}
		}
	}
	if p := got.StatusPage; p != nil {
		report.StatusPage = true
		for _, sec := range p.Sections {
			for _, m := range sec.Monitors {
				if !names[m.Name] {
					report.Warnings = append(report.Warnings, fmt.Sprintf("status page: no monitor in this file is named %q; it shows only if the agent has one by that name (from the UI or Kubernetes)", m.Name))
				}
			}
		}
	}
	report.Valid = len(report.Errors) == 0

	if *format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		for _, w := range report.Warnings {
			fmt.Fprintln(stderr, "warning:", w)
		}
		for _, e := range report.Errors {
			fmt.Fprintln(stderr, "error:", e)
		}
		if report.Valid {
			page := ""
			if report.StatusPage {
				page = " and the status page"
			}
			fmt.Fprintf(stdout, "%s: %d healthchecks, %d heartbeats, %d channels, %d maintenance %s%s, valid\n",
				name, report.Healthchecks, report.Heartbeats, report.Channels, report.Maintenance, plural(report.Maintenance, "window", "windows"), page)
		} else {
			fmt.Fprintf(stderr, "%s: %d %s\n", name, len(report.Errors), plural(len(report.Errors), "problem", "problems"))
		}
	}
	if !report.Valid {
		return 1
	}
	return 0
}

type validationReport struct {
	File         string   `json:"file"`
	Valid        bool     `json:"valid"`
	Healthchecks int      `json:"healthchecks"`
	Heartbeats   int      `json:"heartbeats"`
	Channels     int      `json:"channels"`
	Maintenance  int      `json:"maintenance"`
	StatusPage   bool     `json:"status_page"`
	Errors       []string `json:"errors"`
	Warnings     []string `json:"warnings"`
}

// readMonitorsFile reads path, stdin for "-", or with no path what the agent
// would load: MONITORS_YAML, else MONITORS_FILE.
func readMonitorsFile(path string, stdin io.Reader) (name string, data []byte, err error) {
	switch {
	case path == "-":
		data, err = io.ReadAll(stdin)
		return "stdin", data, err
	case path != "":
		data, err = os.ReadFile(path) //nolint:gosec // G304: the file the user asked to check
		return path, data, err
	case os.Getenv("MONITORS_YAML") != "":
		return "MONITORS_YAML", []byte(os.Getenv("MONITORS_YAML")), nil
	case os.Getenv("MONITORS_FILE") != "":
		path = os.Getenv("MONITORS_FILE")
		data, err = os.ReadFile(path) //nolint:gosec // G304: the agent's own monitors file
		return path, data, err
	}
	return "", nil, fmt.Errorf("nothing to validate: give a file, - for stdin, or set MONITORS_FILE or MONITORS_YAML")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
