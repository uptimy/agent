package backup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// AWS's worked example, "GET Object" in
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
func TestSignMatchesAWSExample(t *testing.T) {
	s := &S3{Region: "us-east-1", AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	s.sign(req, emptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestObjectURLEncodesKey(t *testing.T) {
	s := &S3{Endpoint: "https://s3.example.com/", Bucket: "backups"}
	got := s.objectURL("agents/prod east/uptimy-agent-20261210T150405.123Z.db")
	if want := "https://s3.example.com/backups/agents/prod%20east/uptimy-agent-20261210T150405.123Z.db"; got != want {
		t.Fatalf("got %s", got)
	}
	body := []byte(`<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
	if code, msg := xmlField(body, "Code"), xmlField(body, "Message"); code != "AccessDenied" || !strings.HasPrefix(msg, "Access") {
		t.Fatalf("error body: %q %q", code, msg)
	}
}

// When only the upload of a recent snapshot failed, the retry uploads that
// snapshot instead of taking a new one.
func TestRetryUploadsTheRecentSnapshot(t *testing.T) {
	ctx := context.Background()
	puts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { puts++ }))
	defer srv.Close()
	dir := t.TempDir()
	db := fakeDB{}
	s := &Snapshotter{DB: db, Dir: dir, Every: time.Hour, Keep: 4, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		S3: &S3{Endpoint: srv.URL, Bucket: "b", AccessKey: "k", SecretKey: "s"}}
	name := prefix + time.Now().UTC().Add(-time.Minute).Format(stamp) + suffix
	if err := os.WriteFile(filepath.Join(dir, name), []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.scheduled(ctx)
	st := s.Status()
	if puts != 1 || len(st.Snapshots) != 1 || st.Snapshots[0].File != name || !st.Snapshots[0].Uploaded {
		t.Fatalf("puts %d, status %+v", puts, st)
	}
}

type fakeDB struct{}

func (fakeDB) SnapshotTo(context.Context, string) error {
	return errors.New("no new snapshot expected")
}
