package gcs

import (
	"context"
	"slices"
	"strings"

	"cloud.google.com/go/storage"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"google.golang.org/api/iterator"
)

// Walk visits the children of path in depth-first order.
func (d *driver) Walk(ctx context.Context, path string, f storagedriver.WalkFn, options ...func(*storagedriver.WalkOptions)) error {
	var opts storagedriver.WalkOptions
	for _, o := range options {
		o(&opts)
	}

	var after string
	mustExist := path != "/"
	if hint := opts.StartAfterHint; hint != "" {
		suffix, inside := strings.CutPrefix(hint, strings.TrimSuffix(path, "/")+"/")
		switch {
		case inside:
			after = suffix
			mustExist = false
		case hint == path:
			mustExist = false
		case strings.ReplaceAll(path, "/", "\x00") < strings.ReplaceAll(hint, "/", "\x00"):
			// The whole subtree precedes the cursor. A separator sorts before
			// every sibling character in a depth-first walk.
			return nil
		}
	}
	err := d.walkDir(ctx, path, after, mustExist, f)
	if err == storagedriver.ErrFilledBuffer {
		return nil
	}
	return err
}

func (d *driver) walkDir(ctx context.Context, dir, after string, mustExist bool, f storagedriver.WalkFn) error {
	first, rest, _ := strings.Cut(after, "/")
	children, err := d.listWalkChildren(ctx, dir, first, mustExist)
	if err != nil {
		return err
	}

	parent := strings.TrimSuffix(dir, "/") + "/"
	for _, name := range children.names {
		if err := ctx.Err(); err != nil {
			return err
		}
		child, isObject := children.objects[name]
		if !isObject {
			child.IsDir = true
		}
		child.Path = parent + name
		childAfter := ""
		if name == first {
			childAfter = rest // Resume inside this directory without visiting it again.
		} else {
			err := f(storagedriver.FileInfoInternal{FileInfoFields: child})
			if err == storagedriver.ErrSkipDir {
				continue
			}
			if err != nil {
				return err
			}
		}
		if child.IsDir {
			if err := d.walkDir(ctx, child.Path, childAfter, false, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// Prefixes have no metadata. A directory of tag names therefore needs only the slice.
type walkChildren struct {
	names   []string
	objects map[string]storagedriver.FileInfoFields
}

func (d *driver) listWalkChildren(ctx context.Context, dir, first string, mustExist bool) (walkChildren, error) {
	prefix := d.pathToKey(dir)
	if prefix != "" {
		prefix += "/"
	}
	query := &storage.Query{
		Prefix:                   prefix,
		Delimiter:                "/",
		IncludeTrailingDelimiter: true,
		Projection:               storage.ProjectionNoACL,
	}
	if first != "" {
		// Start at the component itself: "tag-1" sorts between "tag" and "tag/" in GCS.
		query.StartOffset = prefix + first
	}
	if err := query.SetAttrSelection([]string{"Name", "Size", "Updated", "ContentType", "Deleted"}); err != nil {
		return walkChildren{}, err
	}

	var children walkChildren
	objects := d.bucket.Objects(ctx, query)
	for {
		obj, err := objects.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return walkChildren{}, err
		}
		if !obj.Deleted.IsZero() || obj.ContentType == uploadSessionContentType {
			continue
		}
		key := obj.Name
		if key == "" {
			key = obj.Prefix
		}
		if key == prefix {
			mustExist = false // An explicit directory marker, possibly its only object.
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, prefix), "/")
		if name == "" || name < first {
			continue
		}
		children.names = append(children.names, name)
		if obj.Name == "" {
			continue
		}
		if children.objects == nil {
			children.objects = make(map[string]storagedriver.FileInfoFields)
		}
		// As in Stat, an ordinary file takes precedence over a directory marker.
		if prev, ok := children.objects[name]; !ok || prev.IsDir {
			children.objects[name] = storagedriver.FileInfoFields{
				Size:    obj.Size,
				ModTime: obj.Updated,
				IsDir:   strings.HasSuffix(key, "/"),
			}
		}
	}
	if mustExist && len(children.names) == 0 {
		return walkChildren{}, storagedriver.PathNotFoundError{Path: dir}
	}
	// Objects and prefixes arrive separately on each page. A directory marker
	// can appear in both, and "tag-1/" sorts before "tag/" in GCS.
	slices.Sort(children.names)
	children.names = slices.Compact(children.names)
	return children, nil
}
