package notify

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/schema"
)

func TestChannelsAreComplete(t *testing.T) {
	for _, ch := range Channels() {
		if ch.Help == "" || len(ch.Fields) == 0 {
			t.Errorf("%s: needs help text and fields for the form", ch.Type)
		}
		for _, f := range ch.Fields {
			if f.Key == "" || f.Label == "" || f.Input == "" {
				t.Errorf("%s: incomplete field %+v", ch.Type, f)
			}
		}
	}
}

func TestNormalize(t *testing.T) {
	ok := []Notifier{
		{Name: "a", Type: "slack", Config: Config{URL: "https://hooks.slack.com/x"}},
		{Name: "a", Type: "telegram", Config: Config{BotToken: "1:abc", ChatID: "42"}},
	}
	for _, n := range ok {
		if err := n.Normalize(); err != nil {
			t.Errorf("%s: %v", n.Type, err)
		}
	}
	bad := []Notifier{
		{Name: "", Type: "slack", Config: Config{URL: "https://x"}},
		{Name: "a", Type: "slack", Config: Config{URL: "ftp://x"}},
		{Name: "a", Type: "telegram", Config: Config{BotToken: "1:abc"}},
		{Name: "a", Type: "pager", Config: Config{URL: "https://x"}},
	}
	for _, n := range bad {
		if err := n.Normalize(); err == nil {
			t.Errorf("%s %+v: expected an error", n.Type, n.Config)
		}
	}
}

// A failed request must not echo the endpoint, which can carry a secret.
func TestSendErrorHidesSecrets(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens: the request fails before any response

	s := NewSender(slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.PostJSON(ctx, "http://"+addr+"/hooks/SECRET-TOKEN", map[string]string{"text": "x"})
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Fatalf("error leaks the endpoint: %v", err)
	}
}

// A file channel whose ${VAR}s aren't set is checked with each field's
// example value in their place, so every channel's examples must be valid.
func TestExamplesAreValid(t *testing.T) {
	for _, ch := range Channels() {
		cfg := Config{}
		m := cfg.fields()
		for _, f := range ch.Fields {
			if f.Input != schema.Number && f.Input != schema.Switch {
				m[f.Key] = "${TEST_UNSET_" + strings.ToUpper(f.Key) + "}"
			}
		}
		cfg, _ = configFrom(m)
		n := Notifier{Name: ch.Label, Type: ch.Type, Source: SourceFile, Config: cfg}
		if err := n.Normalize(); err != nil {
			t.Errorf("%s with every setting from an unset variable: %v", ch.Type, err)
		}
	}
}

// A receiver that echoes the request back can't put a secret from the
// environment into the stored error, whether the variable holds a token in
// the URL or the whole URL.
func TestFileChannelErrorHidesVariables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprintf(w, "slow down, %s", r.URL.Path)
	}))
	defer srv.Close()
	t.Setenv("TEST_HOOK_TOKEN", "s3cret-token")
	t.Setenv("TEST_HOOK_URL", srv.URL+"/hook/s3cret-token")
	for _, url := range []string{srv.URL + "/hook/${TEST_HOOK_TOKEN}", "${TEST_HOOK_URL}", srv.URL + "/hook/s3cret-token?${TEST_HOOK_TOKEN}"} {
		n := Notifier{Name: "file", Type: "webhook", Source: SourceFile, Config: Config{URL: url}}
		if err := n.Normalize(); err != nil {
			t.Fatal(err)
		}
		err := NewSender(slog.New(slog.NewTextHandler(io.Discard, nil))).Send(context.Background(), n, Alert{Status: "down"})
		if err == nil || strings.Contains(err.Error(), "s3cret-token") || !strings.Contains(err.Error(), "HTTP 429") {
			t.Fatalf("%s: error %v", url, err)
		}
		if IsPermanent(err) {
			t.Fatalf("%s: a 429 is still retried", url)
		}
	}
}
