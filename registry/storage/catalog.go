package storage

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/reference"
)

// Returns a list, or partial list, of repositories in the registry.
// Because it's a quite expensive operation, it should only be used when building up
// an initial set of repositories.
func (reg *registry) Repositories(ctx context.Context, repos []string, last string) (int, error) {
	if len(repos) == 0 {
		return 0, errors.New("attempted to list 0 repositories")
	}

	var found int
	var stoppedPath string

	root, err := pathFor(repositoriesRootPathSpec{})
	if err != nil {
		return 0, err
	}

	startAfter := ""
	if last != "" {
		// A repository's descendants follow its name, but may precede its
		// _manifests directory (for example, 0/0 precedes 0/_manifests).
		// The synthetic "-" component precedes every supported child name.
		startAfter = path.Join(root, last) + "/-"
	}

	err = reg.blobStore.driver.Walk(ctx, root, func(fileInfo driver.FileInfo) error {
		err := handleRepository(fileInfo, root, last, func(repoPath string) error {
			found = insertRepository(repos, found, repoPath)
			return nil
		})
		if found < len(repos) {
			return err
		}

		if found > len(repos) || err == nil {
			stoppedPath = fileInfo.Path()
			return driver.ErrFilledBuffer
		}
		return err
	}, driver.WithStartAfterHint(startAfter))

	if err != nil {
		return min(found, len(repos)), err
	}

	// Complete any parent markers that the full page stopped before. Do this
	// outside Walk: regulated drivers may not allow reentrant operations.
	if stoppedPath != "" {
		tail := repos[len(repos)-1]
		stoppedRepo := stoppedPath[len(root)+1:]
		parentPath := path.Dir(tail)
		for end := len(parentPath); end > 0; end = strings.LastIndexByte(parentPath[:end], '/') {
			parent := parentPath[:end]
			if parent == "." {
				break
			}
			if parent == last || isPathDescendant(last, parent) {
				break
			}
			if !isPathDescendant(stoppedRepo, parent) {
				continue
			}
			component, _, _ := strings.Cut(stoppedRepo[len(parent)+1:], "/")
			if component >= "_manifests" {
				continue
			}
			_, statErr := reg.blobStore.driver.Stat(ctx, path.Join(root, parent, "_manifests"))
			if statErr != nil {
				var missing driver.PathNotFoundError
				if errors.As(statErr, &missing) {
					continue
				}
				return len(repos), statErr
			}
			found = insertRepository(repos, found, parent)
		}
	}

	if stoppedPath != "" || found > len(repos) {
		// There are potentially more repositories to list
		return len(repos), nil
	}

	// We didn't fill the buffer, so that's the end of the list of repos
	return found, io.EOF
}

// insertRepository keeps a late parent before its descendants in the bounded page.
func insertRepository(repos []string, found int, name string) int {
	at := min(found, len(repos))
	for at > 0 && isPathDescendant(repos[at-1], name) {
		at--
	}
	if at < len(repos) {
		end := min(found, len(repos)-1)
		copy(repos[at+1:end+1], repos[at:end])
		repos[at] = name
	}
	// One extra result is enough to know another page is needed.
	return min(found+1, len(repos)+1)
}

func isPathDescendant(name, parent string) bool {
	return len(name) > len(parent) && name[len(parent)] == '/' && strings.HasPrefix(name, parent)
}

// Enumerate applies ingester to each repository
func (reg *registry) Enumerate(ctx context.Context, ingester func(string) error) error {
	root, err := pathFor(repositoriesRootPathSpec{})
	if err != nil {
		return err
	}

	err = reg.blobStore.driver.Walk(ctx, root, func(fileInfo driver.FileInfo) error {
		return handleRepository(fileInfo, root, "", ingester)
	})

	return err
}

// Remove removes a repository from storage
func (reg *registry) Remove(ctx context.Context, name reference.Named) error {
	root, err := pathFor(repositoriesRootPathSpec{})
	if err != nil {
		return err
	}
	repoDir := path.Join(root, name.Name())
	return reg.driver.Delete(ctx, repoDir)
}

// lessPath returns true if one path a is less than path b.
//
// A component-wise comparison is done, rather than the lexical comparison of
// strings.
func lessPath(a, b string) bool {
	// we provide this behavior by making separator always sort first.
	return compareReplaceInline(a, b, '/', '\x00') < 0
}

// compareReplaceInline modifies runtime.cmpstring to replace old with new
// during a byte-wise comparison.
func compareReplaceInline(s1, s2 string, old, new byte) int {
	// TODO(stevvooe): We are missing an optimization when the s1 and s2 have
	// the exact same slice header. It will make the code unsafe but can
	// provide some extra performance.

	l := min(len(s2), len(s1))

	for i := range l {
		c1, c2 := s1[i], s2[i]
		if c1 == old {
			c1 = new
		}

		if c2 == old {
			c2 = new
		}

		if c1 < c2 {
			return -1
		}

		if c1 > c2 {
			return +1
		}
	}

	if len(s1) < len(s2) {
		return -1
	}

	if len(s1) > len(s2) {
		return +1
	}

	return 0
}

// handleRepository calls function fn with a repository path if fileInfo
// has a path of a repository under root and that it is lexographically
// after last. Otherwise, it will return ErrSkipDir or ErrFilledBuffer.
// These should be used with Walk to do handling with repositories in a
// storage.
func handleRepository(fileInfo driver.FileInfo, root, last string, fn func(repoPath string) error) error {
	filePath := fileInfo.Path()

	// lop the base path off
	repo := filePath[len(root)+1:]

	_, file := path.Split(repo)
	if file == "_manifests" {
		repo = strings.TrimSuffix(repo, "/_manifests")
		if repo != last && !isPathDescendant(last, repo) {
			if err := fn(repo); err != nil {
				return err
			}
		}
		return driver.ErrSkipDir
	} else if strings.HasPrefix(file, "_") {
		return driver.ErrSkipDir
	}

	return nil
}
