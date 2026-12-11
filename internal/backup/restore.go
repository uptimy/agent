package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/uptimy/agent/internal/store"
)

// Restore puts a snapshot in place of the database at dbPath. src is a
// local snapshot file, or, with s3 set, a key in that bucket. The snapshot
// is fetched next to the database and checked before anything changes. The
// database it replaces is kept, with its -wal and -shm files, as
// <dbPath>.before-restore-<time>; that name is returned ("" when there was
// no database). Everyone is signed out of the restored database, and
// Litestream's local state for the old database is removed (its replica in
// the bucket is the operator's to delete). Neither the agent nor Litestream
// may be running.
func Restore(ctx context.Context, dbPath, src string, s3 *S3, now time.Time) (string, error) {
	// A new name next to the database: never the snapshot itself, and on the
	// same filesystem for the rename into place.
	f, err := os.CreateTemp(filepath.Dir(dbPath), "."+filepath.Base(dbPath)+".restore-*")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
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
	if err := store.EndSessions(ctx, tmp); err != nil {
		return "", fmt.Errorf("sign everyone out of the snapshot: %w", err)
	}
	// Opening the copy may have left -wal/-shm files; they belong to
	// nothing once it's renamed.
	_ = os.Remove(tmp + "-wal")
	_ = os.Remove(tmp + "-shm")

	// What `litestream reset` does, since its position belongs to the old
	// database. First, so a failure here leaves the database untouched.
	if err := os.RemoveAll(filepath.Join(filepath.Dir(dbPath), "."+filepath.Base(dbPath)+"-litestream")); err != nil {
		return "", fmt.Errorf("remove Litestream's state for the current database: %w", err)
	}
	// The database and its -wal and -shm files move aside together, the
	// sidecars even without a database: a leftover WAL would otherwise be
	// replayed over the snapshot.
	aside := ""
	exts := []string{"", "-wal", "-shm"}
	for _, ext := range exts {
		if _, err := os.Stat(dbPath + ext); err == nil {
			aside = asideName(dbPath, now)
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	if aside != "" {
		var moved []string
		for _, ext := range exts {
			err := os.Rename(dbPath+ext, aside+ext)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				err = fmt.Errorf("move the current database aside: %w", err)
				for _, m := range moved { // put back what moved, so the database stays whole
					if rerr := os.Rename(aside+m, dbPath+m); rerr != nil {
						return "", fmt.Errorf("%w; putting it back failed too (%w): its files are at %s*, move them back to %s*", err, rerr, aside, dbPath)
					}
				}
				return "", err
			}
			moved = append(moved, ext)
		}
	}
	if err := os.Rename(tmp, dbPath); err != nil {
		return aside, err
	}
	return aside, nil
}

// asideName is where the current database is kept: by the time, to the
// millisecond, and never a name that's taken.
func asideName(dbPath string, now time.Time) string {
	t := now.UTC().Truncate(time.Millisecond)
	for {
		name := dbPath + ".before-restore-" + t.Format("20060102T150405.000Z")
		free := true
		for _, ext := range []string{"", "-wal", "-shm"} {
			if _, err := os.Lstat(name + ext); !errors.Is(err, os.ErrNotExist) {
				free = false
			}
		}
		if free {
			return name
		}
		t = t.Add(time.Millisecond)
	}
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
