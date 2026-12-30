package filesystem

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func openReader(name string) (*os.File, error) {
	return openFile(name, syscall.GENERIC_READ, syscall.OPEN_EXISTING)
}

func openWriter(name string) (*os.File, error) {
	return openFile(name, syscall.GENERIC_WRITE, syscall.OPEN_ALWAYS)
}

// os.OpenFile omits FILE_SHARE_DELETE, which prevents upload cleanup
// while another request has the file open.
func openFile(name string, access, disposition uint32) (*os.File, error) {
	if name == "" {
		return nil, &os.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
	}
	path, err := syscall.UTF16PtrFromString(longPath(name))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}

	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	h, err := syscall.CreateFile(
		path,
		access,
		share,
		nil,
		disposition,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err == nil {
		return os.NewFile(uintptr(h), name), nil
	}

	// Match os.OpenFile's error when opening a directory for writing.
	if access == syscall.GENERIC_WRITE && err == syscall.ERROR_ACCESS_DENIED {
		attrs, statErr := syscall.GetFileAttributes(path)
		if statErr == nil && attrs&syscall.FILE_ATTRIBUTE_DIRECTORY != 0 {
			err = syscall.EISDIR
		}
	}
	return nil, &os.PathError{Op: "open", Path: name, Err: err}
}

// Like os.OpenFile, use the extended path syntax for long paths.
// Resolve relative components first, since Windows skips normalization
// for paths with the extended prefix.
func longPath(name string) string {
	const shortPathLimit = 248
	if len(name) < shortPathLimit && filepath.IsAbs(name) {
		return name
	}
	if strings.HasPrefix(name, `\\?\`) || strings.HasPrefix(name, `\\.\`) || strings.HasPrefix(name, `\??\`) {
		return name
	}
	full, err := syscall.FullPath(name)
	if err != nil || len(full) < shortPathLimit {
		return name
	}
	if tail, ok := strings.CutPrefix(full, `\\`); ok {
		return `\\?\UNC\` + tail
	}
	return `\\?\` + full
}
