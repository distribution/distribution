//go:build !windows

package filesystem

import "os"

func openReader(name string) (*os.File, error) {
	return os.Open(name)
}

func openWriter(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE, 0o666)
}
