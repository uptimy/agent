package api

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/uptimy/agent/internal/notify"
)

// A channel from the monitors file is changed in the file: the UI can test
// it, not edit or delete it.
func TestFileChannelIsReadOnly(t *testing.T) {
	t.Setenv("OPS_HOOK", "")
	os.Unsetenv("OPS_HOOK") // restored after the test
	c, st := newTestServerWithStore(t)
	c.login("admin", adminPassword)
	n := notify.Notifier{Name: "Ops", Type: "webhook", Enabled: true, Source: notify.SourceFile, Config: notify.Config{URL: "${OPS_HOOK}"}}
	if err := n.Normalize(); err != nil {
		t.Fatal(err)
	}
	n, err := st.CreateNotifier(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/notifiers/" + strconv.FormatInt(n.ID, 10)
	if code, _ := c.do("PUT", path, map[string]any{"name": "Ops", "type": "webhook", "enabled": false, "config": map[string]string{"url": "https://example.com"}}); code != http.StatusConflict {
		t.Fatalf("update: %d", code)
	}
	if code, _ := c.do("DELETE", path, nil); code != http.StatusConflict {
		t.Fatalf("delete: %d", code)
	}
	code, out := c.do("POST", path+"/test", nil)
	if code != http.StatusBadGateway || out["error"] != "environment variable OPS_HOOK is not set" {
		t.Fatalf("test: %d %v", code, out)
	}
	_, list := c.doList("GET", "/api/notifiers")
	if len(list) != 1 || list[0]["source"] != "file" || list[0]["config"].(map[string]any)["url"] != "${OPS_HOOK}" {
		t.Fatalf("list: %v", list)
	}
}
