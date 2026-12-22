//go:build windows

package filesystem

import (
	"context"
	"errors"
	"os"
	"time"
)

const (
	renameAttempts   = 6
	renameRetryDelay = 10 * time.Millisecond
)

// renameFile retries transient Access Denied errors when Windows replaces a
// destination file that is being concurrently renamed or read.
func renameFile(ctx context.Context, source, dest string) error {
	var err error
	for attempt := range renameAttempts {
		err = os.Rename(source, dest)
		if err == nil || !errors.Is(err, os.ErrPermission) {
			return err
		}
		if attempt == renameAttempts-1 {
			break
		}
		timer := time.NewTimer(renameRetryDelay * time.Duration(attempt+1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
	return err
}
