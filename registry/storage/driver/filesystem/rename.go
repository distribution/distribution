//go:build !windows

package filesystem

import (
	"context"
	"os"
)

func renameFile(_ context.Context, source, dest string) error {
	return os.Rename(source, dest)
}
