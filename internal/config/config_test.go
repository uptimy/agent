package config

import (
	"strings"
	"testing"
	"time"
)

func TestSnapshotsAndS3(t *testing.T) {
	// Off by default.
	c, err := Load()
	if err != nil || c.SnapshotEvery != 0 || c.S3 != nil || c.SnapshotKeep != 4 {
		t.Fatalf("default: %+v %v", c, err)
	}

	t.Setenv("SNAPSHOT_EVERY", "5m")
	if _, err := Load(); err == nil {
		t.Fatal("5m accepted")
	}
	t.Setenv("SNAPSHOT_EVERY", "")

	// A bucket alone isn't enough.
	t.Setenv("S3_BUCKET", "backups")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "S3_ENDPOINT, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY") {
		t.Fatalf("partial S3: %v", err)
	}
	t.Setenv("S3_ENDPOINT", "s3.example.com")
	t.Setenv("S3_ACCESS_KEY_ID", "key")
	t.Setenv("S3_SECRET_ACCESS_KEY", "secret")
	if _, err := Load(); err == nil {
		t.Fatal("endpoint without https:// accepted")
	}

	// S3 turns snapshots on every 6h, and the prefix is a folder.
	t.Setenv("S3_ENDPOINT", "https://s3.example.com")
	t.Setenv("S3_PREFIX", "/agents/prod")
	c, err = Load()
	if err != nil || c.SnapshotEvery != 6*time.Hour || c.S3 == nil || c.S3.Prefix != "agents/prod/" {
		t.Fatalf("with S3: %+v %+v %v", c, c.S3, err)
	}
	t.Setenv("SNAPSHOT_EVERY", "1h")
	if c, _ := Load(); c.SnapshotEvery != time.Hour {
		t.Fatalf("SNAPSHOT_EVERY ignored: %s", c.SnapshotEvery)
	}
}
