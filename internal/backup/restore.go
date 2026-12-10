package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/uptimy/agent/internal/store"
)

// Restore puts a snapshot in place of the database at dbPath. src is a
// local snapshot file, or, with s3 set, a key in that bucket. The snapshot
// is fetched next to the database and checked before anything changes. The
// database it replaces is kept, with its -wal and -shm files, as
// <dbPath>.before-restore-<time>; that name is returned ("" when there was
// no database). The agent must not be running.
func Restore(ctx context.Context, dbPath, src string, s3 *S3, now time.Time) (string, error) {
	tmp := dbPath + ".restore"
	defer os.Remove(tmp)
	var err error
	if s3 != nil {
		err = s3.Download(ctx, src, tmp)
	} else {
		err = copyFile(src, tmp)
	}
	if err != nil {
		return "", err
	}
	if err := store.CheckSnapshot(ctx, tmp); err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	// Opening the copy may have left -wal/-shm files; they belong to
	// nothing once it's renamed.
	_ = os.Remove(tmp + "-wal")
	_ = os.Remove(tmp + "-shm")

	aside := ""
	if _, err := os.Stat(dbPath); err == nil {
		aside = dbPath + ".before-restore-" + now.UTC().Format("20060102T150405Z")
		for _, ext := range []string{"", "-wal", "-shm"} {
			if err := os.Rename(dbPath+ext, aside+ext); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("move the current database aside: %w", err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(tmp, dbPath); err != nil {
		return aside, err
	}
	return aside, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // G304: the file the restore command was given
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: next to the database
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
