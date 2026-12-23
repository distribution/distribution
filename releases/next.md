# Pending release notes

## Size-based eviction for pull-through caches

Mirrors can now evict the least recently used content. To enable LRU
eviction, set `storage.delete.enabled: true`, specify a positive
`proxy.evictionpolicy.lru.maxsize` in bytes and omit `proxy.ttl`.
Existing TTL settings continue to work when the size limit is unset or zero.

**Plan for startup time and request charges.** With LRU eviction enabled,
the mirror scans storage on first use and whenever it lacks a valid index,
including after a crash. Large object stores can take hours to scan.
Set a positive `http.draintimeout` and allow a clean shutdown to save the
index and skip the next scan. Review the [driver-specific startup costs](../docs/content/about/configuration.md#startup-cost-of-size-based-eviction)
and adjust startup probes before rollout.

**Before enabling this on an existing mirror**, check upstream availability
and connectivity to Redis if configured for blob descriptors. Startup removes
legacy layer and manifest revision links such as SHA-384 or SHA-512 links
to SHA-256 data. Cleanup preserves the underlying data but fails startup
if it cannot invalidate stale descriptors. The next pull through a removed
link requires a fresh download and may fail offline. Both stored copies
count toward the size limit until evicted.

**Switching back to TTL** does not restore old expiration deadlines.
Enabling size-based eviction discards them. After a switch back, the mirror
schedules new downloads for expiration. Existing content can remain indefinitely.
The mirror warns when it discards a saved LRU index. See
[Switching back to TTL](../docs/content/recipes/mirror.md#switching-back-to-ttl)
to start with an empty cache and reclaim the old storage.
