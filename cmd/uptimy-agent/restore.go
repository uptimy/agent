package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/uptimy/agent/internal/backup"
	"github.com/uptimy/agent/internal/config"
)

const restoreUsage = `usage: uptimy-agent restore [--if-empty] <snapshot>

<snapshot> is one of:
  a snapshot file          e.g. /data/snapshots/uptimy-agent-20261210T060000.000Z.db
  s3://<bucket>/<key>      a snapshot in a bucket, with the S3_* settings' endpoint and keys
  latest                   the newest snapshot in S3_BUCKET under S3_PREFIX

Stop the agent first. The current database is kept next to it as
uptimy-agent.db.before-restore-<time>.

  --if-empty   do nothing when there already is a database (for an init container)`

// restore puts a snapshot in place of the agent's database.
func restore(args []string, stdout, stderr io.Writer) int {
	var src string
	ifEmpty := false
	for _, a := range args {
		switch {
		case a == "--if-empty":
			ifEmpty = true
		case src == "" && !strings.HasPrefix(a, "-"):
			src = a
		default:
			fmt.Fprintln(stderr, restoreUsage)
			return 2
		}
	}
	if src == "" {
		fmt.Fprintln(stderr, restoreUsage)
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dbPath := cfg.DatabasePath()
	if ifEmpty {
		if _, err := os.Stat(dbPath); err == nil {
			fmt.Fprintln(stdout, "there already is a database; nothing restored")
			return 0
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	ctx := context.Background()
	s3 := bucket(cfg)
	switch {
	case src == "latest":
		if s3 == nil {
			fmt.Fprintln(stderr, "restore latest needs a bucket (S3_ENDPOINT, S3_BUCKET and the keys); give a snapshot file instead")
			return 1
		}
		key, err := s3.Latest(ctx)
		if err != nil {
			fmt.Fprintln(stderr, "find the newest snapshot:", err)
			return 1
		}
		if key == "" {
			if ifEmpty {
				fmt.Fprintf(stdout, "no snapshot in s3://%s/%s yet; starting with an empty database\n", s3.Bucket, s3.Prefix)
				return 0
			}
			fmt.Fprintf(stderr, "no snapshot in s3://%s/%s\n", s3.Bucket, s3.Prefix)
			return 1
		}
		src = key
	case strings.HasPrefix(src, "s3://"):
		if s3 == nil {
			fmt.Fprintln(stderr, "restoring from S3 needs S3_ENDPOINT, S3_BUCKET and the keys")
			return 1
		}
		b, key, _ := strings.Cut(strings.TrimPrefix(src, "s3://"), "/")
		if b == "" || key == "" {
			fmt.Fprintln(stderr, "give the snapshot as s3://<bucket>/<key>")
			return 1
		}
		s3.Bucket, src = b, key
	default:
		s3 = nil
	}

	from := src
	if s3 != nil {
		from = "s3://" + s3.Bucket + "/" + src
	}
	aside, err := backup.Restore(ctx, dbPath, src, s3, time.Now())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && s3 == nil {
			fmt.Fprintf(stderr, "no snapshot file %s\n", src)
			return 1
		}
		fmt.Fprintln(stderr, "restore:", err)
		return 1
	}
	fmt.Fprintf(stdout, "restored %s\n", from)
	if aside != "" {
		fmt.Fprintf(stdout, "the previous database is kept as %s\n", aside)
	}
	return 0
}

// bucket is the S3 client for the S3_* settings, nil when they're unset.
func bucket(cfg config.Config) *backup.S3 {
	s3 := cfg.S3
	if s3 == nil {
		return nil
	}
	return &backup.S3{Endpoint: s3.Endpoint, Region: s3.Region, Bucket: s3.Bucket, Prefix: s3.Prefix,
		AccessKey: s3.AccessKey, SecretKey: s3.SecretKey}
}
