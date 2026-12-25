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

By default, the mirror expires cached content after seven days. The next
pull fetches it from the upstream registry again.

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
> Enabling LRU eviction also discards saved TTL deadlines. Switching back to
> TTL leaves existing content without an expiration deadline.
> See the [mirror upgrade notes](../about/configuration.md#proxy).

To ensure best performance and guarantee correctness the Registry cache should
be configured to use the `filesystem` driver for storage.

### Switching back to TTL

Switching eviction policies leaves cached images in storage. To start
with an empty cache and reclaim space, follow these steps.

1. Check that the upstream registry is reachable, then stop the mirror.
2. Remove `proxy.evictionpolicy`, configure `proxy.ttl` and point the storage
   driver at a new, empty directory or object prefix outside the old root.
   If you cache blob descriptors in Redis, use a fresh, dedicated Redis
   database or instance so old descriptors cannot produce false cache hits.
3. Start the mirror and verify that it can pull and serve an image.
4. Once you no longer need the old cache, remove its dedicated directory
   or object prefix. Check that no other registry uses it first.

Changing the storage root alone does not free space. Allow room for both
caches until you remove the old one.

## Run a Registry as a pull-through cache

The easiest way to run a registry as a pull through cache is to run the official
Registry image.
At least, you need to specify `proxy.remoteurl` within `/etc/distribution/config.yml`
as described in the following subsection.

Each mirror maintains its own cache state. When using LRU eviction, give each
mirror its own storage backend. Mirrors sharing storage cannot coordinate
eviction or protect each other's active pulls.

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
  trustedrealms: ["https://auth.example.com"]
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
