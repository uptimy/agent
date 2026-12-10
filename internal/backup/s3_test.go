package backup_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptimy/agent/internal/backup"
)

// A real S3-compatible server (CI runs Versity Gateway): each snapshot is
// uploaded under the prefix, byte for byte.
func TestUploadToS3(t *testing.T) {
	endpoint := os.Getenv("AGENT_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("AGENT_TEST_S3_ENDPOINT not set")
	}
	ctx := context.Background()
	s3 := &backup.S3{Endpoint: endpoint, Bucket: "uptimy-test-" + time.Now().Format("150405.000000000")[7:],
		Prefix: "agents/test/", AccessKey: os.Getenv("AGENT_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("AGENT_TEST_S3_SECRET_KEY")}
	if err := s3.CreateBucket(ctx); err != nil {
		t.Fatal(err)
	}
	s := snapshotter(newStore(t), filepath.Join(t.TempDir(), "snapshots"))
	s.S3 = s3
	snap, err := s.Take(ctx)
	if err != nil || !snap.Uploaded {
		t.Fatalf("take: %+v %v", snap, err)
	}
	local, err := os.ReadFile(filepath.Join(s.Dir, snap.File))
	if err != nil {
		t.Fatal(err)
	}
	got := filepath.Join(t.TempDir(), "got.db")
	if err := s3.Download(ctx, "agents/test/"+snap.File, got); err != nil {
		t.Fatal(err)
	}
	remote, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(local, remote) {
		t.Fatalf("uploaded %d bytes, local %d", len(remote), len(local))
	}
	st := s.Status()
	if st.UploadTo != "s3://"+s3.Bucket+"/agents/test/" || len(st.Snapshots) != 1 || !st.Snapshots[0].Uploaded {
		t.Fatalf("status %+v", st)
	}

	// Wrong keys: the snapshot is kept, the upload error says why.
	s.S3 = &backup.S3{Endpoint: endpoint, Bucket: s3.Bucket, AccessKey: s3.AccessKey, SecretKey: "wrong"}
	if snap, err := s.Take(ctx); err == nil || snap.Uploaded || snap.File == "" {
		t.Fatalf("wrong key: %+v %v", snap, err)
	}
	if st := s.Status(); !strings.Contains(st.Error, "uploading") || st.Snapshots[0].Uploaded {
		t.Fatalf("status after a failed upload: %+v", st)
	}
}

// A failed upload keeps the snapshot, and Run retries until it's in.
func TestFailedUploadIsRetried(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") ||
			r.Header.Get("X-Amz-Content-Sha256") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if fail.Load() {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`))
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	s := snapshotter(newStore(t), filepath.Join(t.TempDir(), "snapshots"))
	s.S3 = &backup.S3{Endpoint: srv.URL, Bucket: "b", AccessKey: "key", SecretKey: "secret"}
	if _, err := s.Take(ctx); err == nil || !strings.Contains(err.Error(), "403 AccessDenied: Access Denied") {
		t.Fatalf("take: %v", err)
	}
	if st := s.Status(); len(st.Snapshots) != 1 || st.Snapshots[0].Uploaded || st.Error == "" {
		t.Fatalf("after a failed upload: %+v", st)
	}
	fail.Store(false)

	s.Every = 200 * time.Millisecond // retried after min(Every, 1h)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for st := s.Status(); st.Error != "" || !st.Snapshots[0].Uploaded; st = s.Status() {
		if time.Now().After(deadline) {
			t.Fatalf("not retried: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// The upload target shows in the status.
func TestStatusShowsUploadTarget(t *testing.T) {
	s := snapshotter(newStore(t), t.TempDir())
	s.S3 = &backup.S3{Bucket: "backups", Prefix: "agent/"}
	if got := s.Status().UploadTo; got != "s3://backups/agent/" {
		t.Fatalf("upload to %q", got)
	}
}

// A redirect, say to a login page, is a failed upload, not a 200.
func TestRedirectIsAFailedUpload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			w.Write([]byte("sign in"))
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	}))
	defer srv.Close()
	s := snapshotter(newStore(t), filepath.Join(t.TempDir(), "snapshots"))
	s.S3 = &backup.S3{Endpoint: srv.URL, Bucket: "b", AccessKey: "key", SecretKey: "secret"}
	if _, err := s.Take(context.Background()); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("take: %v", err)
	}
	if st := s.Status(); st.Snapshots[0].Uploaded {
		t.Fatalf("marked uploaded after a redirect: %+v", st)
	}
}

// A snapshot uploaded to one bucket isn't shown as uploaded after a move
// to another.
func TestUploadedMeansThisBucket(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	s := snapshotter(newStore(t), filepath.Join(t.TempDir(), "snapshots"))
	s.S3 = &backup.S3{Endpoint: srv.URL, Bucket: "a", AccessKey: "key", SecretKey: "secret"}
	if snap, err := s.Take(context.Background()); err != nil || !snap.Uploaded {
		t.Fatalf("take: %+v %v", snap, err)
	}
	if st := s.Status(); !st.Snapshots[0].Uploaded {
		t.Fatalf("not uploaded: %+v", st)
	}
	s.S3 = &backup.S3{Endpoint: srv.URL, Bucket: "b", AccessKey: "key", SecretKey: "secret"}
	if st := s.Status(); st.Snapshots[0].Uploaded {
		t.Fatalf("uploaded to bucket a, shown as in b: %+v", st)
	}
}
