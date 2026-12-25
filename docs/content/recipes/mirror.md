---
description: Setting-up a local mirror for Docker Hub images
keywords: registry, on-prem, images, tags, repository, distribution, mirror, Hub, recipe, advanced
title: Registry as a pull through cache
---

## Use-case

If you have multiple consumers of containers running in your environment, such as
multiple physical or virtual machines using containers, or a Kubernetes cluster,
each consumer fetches an images it doesn't have locally, from the external registry.
You can run a local registry mirror and point all your consumers
there, to avoid this extra internet traffic.

### Alternatives

Alternatively, if the set of images you are using is well delimited, you can
simply pull them manually and push them to a simple, local, private registry.

Furthermore, if your images are all built in-house, not using the Hub at all and
relying entirely on your local registry is the simplest scenario.

### Gotcha

It's currently possible to mirror only one upstream registry at a time.

The URL of a pull-through registry mirror must be the root of a domain.
No path components other than an optional trailing slash (`/`) are allowed.
The following table shows examples of allowed and disallowed mirror URLs.

| URL                                    | Allowed |
| -------------------------------------- | ------- |
| `https://mirror.company.example`       | Yes     |
| `https://mirror.company.example/`      | Yes     |
| `https://mirror.company.example/foo`   | No      |
| `https://mirror.company.example#bar`   | No      |
| `https://mirror.company.example?baz=1` | No      |

> **Note**
>
> Mirrors of Docker Hub are still subject to Docker's [fair usage policy](https://docs.docker.com/docker-hub/usage/).

### Solution

The Registry can be configured as a pull through cache. In this mode a Registry
responds to all normal docker pull requests but stores all content locally.

## How does it work?

The first time you request an image from your local registry mirror, it pulls
the image from the public Docker registry and stores it locally before handing
it back to you. On subsequent requests, the local registry mirror is able to
serve the image from its own storage.

### What if the content changes on the Hub?

When a pull is attempted with a tag, the Registry checks the remote to
ensure if it has the latest version of the requested content. Otherwise, it
fetches and caches the latest content.

### What about my disk?

To ensure best performance and guarantee correctness the Registry cache should
be configured to use the `filesystem` driver for storage.

With storage deletion enabled, the mirror expires content after a fixed
time by default. You can instead set a size limit to keep frequently
used content in the cache.

#### Time-based expiry

When you enable `storage.delete.enabled`, the mirror checks for expired
layers and manifest revisions every five seconds. Each repository gets
its own timer, starting when the mirror caches the content. The default
lifetime is seven days. You can change it with `proxy.ttl` or set it to
`0` to turn expiry off. Pulling cached content doesn't reset the timer.

For example, suppose two repositories share a layer. The mirror caches the
layer for the first repository on Monday and the second on Wednesday.
With the default lifetime, the first repository's link expires the following
Monday. The second can still serve the layer until Wednesday, even if the
upstream registry is offline. Once the last known link expires and local
transfers finish, the mirror can delete the shared data.

Turning off expiry or storage deletion clears the mirror's saved deadlines
and pending deletions. When you turn expiry back on, the mirror gives each
untracked link a full lifetime on its first pull if the data is still there.

During [read-only maintenance](../about/configuration.md#readonly), the
mirror serves only cached content. It leaves the schedule untouched and
doesn't fetch missing content from upstream.

#### What happens after a restart?

The mirror loads its saved deadlines without listing repositories. On
upgrade, it imports `/scheduler-state.json` and checks older links that
use a digest algorithm other than SHA-256. It saves subsequent changes to
`/scheduler-state-v2.json`.

An unexpected stop can leave recently cached content out of the schedule.
On the first pull, the mirror checks the link and the data in storage.
If both are present, the mirror gives an unrecorded link a full lifetime.
If another repository's timer expired first, the shared data may already
be gone. The mirror then needs to reach the upstream registry to refill it.

The mirror also looks for data left behind by interrupted writes. Every five
minutes it checks one of 256 groups of blobs for each digest algorithm.
It can remove an untracked file once its modification time is at least
`proxy.ttl` in the past. Checking all groups takes about 21 hours and
20 minutes if uninterrupted. This separate check runs alongside ordinary
expiry. Small repository links can remain after the data is removed.

#### What if a client downloads directly from storage?

After redirecting a client, the mirror keeps the data for 20 minutes, or
longer if CloudFront uses a longer URL lifetime. On restart, it allows
another such interval for previously issued URLs, even if you disabled
redirects in the meantime. When there is no saved schedule, the mirror uses
the current storage driver's URL lifetime. If you're shortening that
lifetime at the same time, let old URLs expire before enabling expiry.
Static or custom URLs can outlive this interval.
To keep data available for the entire transfer, set
`storage.redirect.disable: true` to stream through the mirror. Filesystem
storage already streams through the mirror.

#### Size-based eviction

A successful pull moves the content to the back of the eviction queue.
The mirror removes the least recently used content first when it exceeds
the size limit. Content can stay cached indefinitely while there is room.

To use [least recently used eviction](../about/configuration.md#proxy),
enable `storage.delete.enabled`, omit `proxy.ttl` and set a target in bytes.
This example sets a 10 GiB target.

```yaml
proxy:
  remoteurl: https://registry-1.docker.io
  evictionpolicy:
    lru:
      maxsize: 10737418240
```

Allow extra disk space while pulls and evictions finish.
Set a positive `http.draintimeout` and allow the mirror to shut down
cleanly so it can save its index and skip the scan on the next startup.

> **Plan for a full storage scan on first use and after a crash.**
> The mirror cannot serve pulls until the scan finishes. On object storage
> this can take hours and generate substantial request charges. Check the
> [startup cost for your driver](../about/configuration.md#startup-cost-of-size-based-eviction)
> and allow enough time for startup probes.

> **Before enabling LRU eviction on an existing mirror**, check upstream
> availability. At startup the mirror removes legacy layer and manifest
> revision links that use a different digest algorithm from the SHA-256
> data they reference. Pulling through a removed link requires a fresh download.
> Let outstanding storage redirects expire before switching to LRU.
> The mirror may evict content as soon as it starts.

Switching to LRU clears saved TTL deadlines. When you switch back to
time-based expiry, the mirror gives existing links a new lifetime on
their first pull if the data is still present. The periodic check for
untracked data can remove older files before then.

## Run a Registry as a pull-through cache

The easiest way to run a registry as a pull through cache is to run the official
Registry image.
At least, you need to specify `proxy.remoteurl` within `/etc/distribution/config.yml`
as described in the following subsection.

Use **one writer per storage directory or bucket prefix** when automatic
expiry or size-based eviction is enabled. Each mirror knows only about
its own writes. It could delete data another writer still needs. Give
each mirror its own storage prefix and descriptor cache, and keep
writable registries separate.

If multiple mirrors share storage, set `proxy.ttl: 0` on every instance.
Concurrent pulls on different mirrors can still make multiple upstream
requests.

> **Note**
>
> Service accounts included in the Team plan are limited to 5,000 pulls per day.
> See [Service Accounts](https://docs.docker.com/docker-hub/service-accounts/) for more details.

### Configure the cache

To configure a Registry to run as a pull through cache, the addition of a
`proxy` section is required to the config file.

To access private images on the Docker Hub, a username and password can
be supplied.

```yaml
proxy:
  remoteurl: https://registry-1.docker.io
  username: [username]
  password: [password]
  ttl: 168h
```

> **Warning**: If you specify a username and password, it's very important to
> understand that private resources that this user has access to Docker Hub is
> made available on your mirror. **You must secure your mirror** by
> implementing authentication if you expect these resources to stay private!

> **Warning**: For the scheduler to clean up old entries, `delete` must
> be enabled in the registry configuration. See
> [Registry Configuration](../about/configuration.md) for more details.

For an upstream with a separate token service, configure the service's HTTPS
origin on the cache.

```yaml
proxy:
  remoteurl: https://registry.example.com
  trust:
    realms: ["https://auth.example.com"]
```

Clients can pull explicitly through this cache, for example with
`docker pull mirror.company.example/team/image:tag`.

### Configure the Docker daemon

Either pass the `--registry-mirror` option when starting `dockerd` manually,
or edit [`/etc/docker/daemon.json`](https://docs.docker.com/engine/reference/commandline/dockerd/#daemon-configuration-file)
and add the `registry-mirrors` key and value, to make the change persistent.

```json
{
  "registry-mirrors": ["https://mirror.company.example"]
}
```

> **Note**
>
> The mirror URL must be the root of the domain.

> **Note**
>
> The Docker daemon's `registry-mirrors` setting applies only to Docker Hub.
> Address the cache explicitly when pulling images from another upstream registry.

Save the file and reload Docker for the change to take effect.

> Some log messages that appear to be errors are actually informational messages.
>
> Check the `level` field to determine whether
> the message is warning you about an error or is giving you information.
> For example, this log message is informational:
>
> ```conf
> time="2017-06-02T15:47:37Z" level=info msg="error statting local store, serving from upstream: unknown blob" go.version=go1.7.4
> ```
>
> It's telling you that the file doesn't exist yet in the local cache and is
> being pulled from upstream.
