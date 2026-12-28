package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

// Keep the old file readable by releases that predate link-aware expiry.
const (
	checkpointPath    = "/scheduler-state-v2.json"
	legacyPath        = "/scheduler-state.json"
	checkpointVersion = 2
)

func (k key) MarshalText() ([]byte, error) {
	prefix := "b/"
	if k.Manifest {
		prefix = "m/"
	}
	return []byte(prefix + k.Repository + "@" + k.Digest.String()), nil
}

func (k *key) UnmarshalText(raw []byte) error {
	kind, link, _ := strings.Cut(string(raw), "/")
	if kind != "b" && kind != "m" {
		return fmt.Errorf("invalid cache entry %q", raw)
	}
	name, value, ok := strings.Cut(link, "@")
	if _, err := reference.WithName(name); !ok || err != nil {
		return fmt.Errorf("invalid cache link %q", raw)
	}
	k.Repository, k.Manifest = name, kind == "m"
	dgst, err := digest.Parse(value)
	k.Digest = dgst
	return err
}

func (e *entry) invalid() bool {
	return e == nil || e.Expiry.IsZero() || (e.Target != "" && e.Target.Validate() != nil)
}

// Duration applies to new redirects. Expiry protects redirects issued before
// the last restart, even if redirects are now disabled.
type redirectProtection struct {
	Duration time.Duration `json:"duration,omitempty"`
	Expiry   time.Time     `json:"expiry,omitzero"`
}

// A checkpoint separates scheduled links from pending removals so the
// worker can resume those removals even if the clock moves backwards.
type checkpoint struct {
	Version   uint               `json:"version"`
	Redirects redirectProtection `json:"redirects,omitzero"`
	Entries   map[key]*entry     `json:"entries"`
	Pending   map[key]*entry     `json:"pending,omitempty"`
	Deletions []digest.Digest    `json:"deletions,omitempty"`
}

func readCheckpoint(ctx context.Context, d driver.StorageDriver) (checkpoint, error) {
	b, err := d.GetContent(ctx, checkpointPath)
	if errors.As(err, new(driver.PathNotFoundError)) {
		return checkpoint{}, nil
	}
	if err != nil {
		return checkpoint{}, err
	}
	var cp checkpoint
	if err := json.Unmarshal(b, &cp); err != nil {
		return checkpoint{}, err
	}
	if cp.Version != checkpointVersion || cp.Entries == nil || cp.Redirects.Duration < 0 {
		return checkpoint{}, fmt.Errorf("invalid cache checkpoint at %s", checkpointPath)
	}
	for k, e := range cp.Entries {
		if e.invalid() {
			return checkpoint{}, fmt.Errorf("invalid cache entry for %s", k.Digest)
		}
	}
	for k, e := range cp.Pending {
		if cp.Entries[k] != nil || e.invalid() {
			return checkpoint{}, fmt.Errorf("invalid pending unlink for %s", k.Digest)
		}
	}
	for _, d := range cp.Deletions {
		if err := d.Validate(); err != nil {
			return checkpoint{}, fmt.Errorf("invalid blob deletion %q: %w", d, err)
		}
	}
	return cp, nil
}

// readLegacy imports the original timer file. Only non-canonical
// links can be legacy aliases. Resolve those before counting shared owners.
func readLegacy(ctx context.Context, d driver.StorageDriver, store storage.Cache) (map[key]*entry, error) {
	b, err := d.GetContent(ctx, legacyPath)
	if errors.As(err, new(driver.PathNotFoundError)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var timers map[string]schedulerEntry
	if err := json.Unmarshal(b, &timers); err != nil {
		return nil, err
	}
	entries := make(map[key]*entry, len(timers))
	for name, timer := range timers {
		ref, err := reference.Parse(name)
		canonical, ok := ref.(reference.Canonical)
		switch {
		case err != nil || !ok:
			return nil, fmt.Errorf("invalid reference %q in %s", name, legacyPath)
		case timer.Expiry.IsZero():
			return nil, fmt.Errorf("missing expiry for %q in %s", name, legacyPath)
		case timer.EntryType != entryTypeBlob && timer.EntryType != entryTypeManifest:
			return nil, fmt.Errorf("unknown entry type %d for %q in %s", timer.EntryType, name, legacyPath)
		}
		k := key{Repository: canonical.Name(), Digest: canonical.Digest(), Manifest: timer.EntryType == entryTypeManifest}
		target := k.Digest
		if target.Algorithm() != digest.Canonical {
			target, err = store.Resolve(ctx, storage.CacheLink(k))
			if err != nil {
				return nil, err
			}
			if target == "" {
				continue
			}
		}
		entries[k] = newEntry(k, target, timer.Expiry)
	}
	return entries, nil
}

func (c checkpoint) write(ctx context.Context, d driver.StorageDriver) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return d.PutContent(ctx, checkpointPath, b)
}

// reset discards deadlines and pending deletions before untracked writes
// can invalidate them. Keep the longer duration to protect outstanding redirects.
func (c *checkpoint) reset(ctx context.Context, d driver.StorageDriver, store storage.Cache) error {
	if c.Version == 0 {
		// Leave the legacy file available for rollback, but prevent a later
		// restart from importing deadlines that predate untracked writes.
		_, err := d.Stat(ctx, legacyPath)
		if errors.As(err, new(driver.PathNotFoundError)) {
			return nil
		}
		if err != nil {
			return err
		}
		c.Version = checkpointVersion
		c.Entries = make(map[key]*entry)
		c.Redirects.Duration = driver.RedirectGrace(d)
		return c.write(ctx, d)
	}

	duration := store.RedirectGrace()
	if len(c.Entries) == 0 && len(c.Pending) == 0 && len(c.Deletions) == 0 && c.Redirects.Duration >= duration {
		return nil
	}

	clear(c.Entries)
	clear(c.Pending)
	c.Deletions = nil
	c.Redirects.Duration = max(c.Redirects.Duration, duration)
	return c.write(ctx, d)
}

// restore imports legacy timers on upgrade and protects redirects issued
// before the restart, even if the configured duration has since changed.
func (c *checkpoint) restore(ctx context.Context, d driver.StorageDriver, store storage.Cache) error {
	changed := false
	if c.Version == 0 {
		entries, err := readLegacy(ctx, d, store)
		if err != nil {
			return err
		}
		// Without a checkpoint the previous run may have issued URLs
		// even if redirects are disabled now.
		c.Version = checkpointVersion
		c.Redirects.Duration = driver.RedirectGrace(d)
		changed = entries != nil || c.Redirects.Duration > 0
		c.Entries = entries
		if c.Entries == nil {
			c.Entries = make(map[key]*entry)
		}
	}
	if c.Redirects.Duration > 0 {
		if expiry := time.Now().Add(c.Redirects.Duration); expiry.After(c.Redirects.Expiry) {
			c.Redirects.Expiry = expiry
		}
	}
	if duration := store.RedirectGrace(); c.Redirects.Duration != duration {
		c.Redirects.Duration = duration
		changed = true
	}
	if changed {
		return c.write(ctx, d)
	}
	return nil
}
