---
description: Explains how to use the cloudflarehmac storage middleware
keywords: registry, service, driver, images, storage, middleware, hmac, cloudflare
title: Cloudflare HMAC middleware
---

A storage middleware which appends a timed-HMAC token to the URL returned by the storage
driver, so that a Cloudflare WAF rule calling `is_timed_hmac_valid_v0()` can validate the
redirect at the edge.

This is useful when a CDN hostname fronts the storage bucket and does not itself check the
storage provider's presigned URL signature.

## Origin requirements

The origin behind the CDN **must not validate the presigned signature**. A typical setup
is a Cloudflare R2 bucket served through an
[R2 custom domain](https://developers.cloudflare.com/r2/buckets/public-buckets/#custom-domains),
which serves objects without checking the query string.

The request flow is:

1. `redirect` builds the URL from its `baseurl` and the blob path. The storage driver
   does not presign anything.
2. `cloudflarehmac` appends the token as the only query parameter.
3. A Cloudflare WAF rule validates the token and blocks the request if it is missing,
   invalid or expired.
4. The request reaches the origin (the R2 custom domain), which serves the object. The
   token passes through but is not checked.

The token is then the only access control on the CDN hostname. Keep the secret private, and
make sure the WAF rule covers every request to that hostname.

`cloudflarehmac` also works after `rewrite`, in which case the token follows the presigned query
parameters. Prefer `redirect`: with `rewrite` every redirect URL carries `X-Amz-*`
parameters the origin ignores, including `X-Amz-Credential`, which exposes the access key ID.

{{< hint type=warning >}}
An origin that validates AWS Signature Version 4 (for example AWS S3, or R2's S3 API
endpoint) rejects these requests with `SignatureDoesNotMatch`. SigV4 signs every query
parameter, as well as the host and path, so the extra token parameter invalidates the
signature, and so do the host and path changes made by `rewrite`. With `redirect` there is
no signature at all. Such an origin can only work
if the CDN restores the original host and path, and strips the token parameter, before
forwarding the request. This setup is not covered here.
{{< /hint >}}

## Token format

```
verify=<unix-seconds>-<base64url(HMAC-SHA256(secret, message + unix-seconds))>
```

The base64 uses the URL-safe alphabet with no padding, so the token needs no percent-encoding.
The WAF rule must therefore pass `"s"` as its `flags` argument.

`message` is everything in the request URI that precedes the token: the URL-escaped path,
plus the existing query string if there is one. With `redirect` it is the path alone:

```
/docker/registry/v2/blobs/sha256/ab/abcd/data
```

With `rewrite` it includes the presigned query:

```
/docker/registry/v2/blobs/sha256/ab/abcd/data?X-Amz-Algorithm=...&X-Amz-Signature=...
```

1. **The token is always the last parameter in the query string.** Cloudflare parses it
   positionally from the end of the URI.
2. **The existing query string is signed too**, and is preserved byte for byte.

List this middleware after `redirect` (or `rewrite`), otherwise the message covers a URI the client never
requests and every validation fails.

## Parameters

* `secret` (required unless `secretfile` is set): the shared secret, inline. Mutually
  exclusive with `secretfile`.
* `secretfile` (required unless `secret` is set): path to a file holding the shared secret.
  Leading and trailing whitespace is stripped. Mutually exclusive with `secret`.
* `param` (optional): query parameter name for the token. Defaults to `verify`.

## Example configuration

```yaml
storage:
  s3:
    region: auto
    regionendpoint: https://<account-id>.r2.cloudflarestorage.com
    bucket: registry
middleware:
  storage:
    - name: redirect
      options:
        baseurl: https://cdn.example.com
    - name: cloudflarehmac
      options:
        secretfile: /etc/registry/cdn-hmac-secret
```

`cdn.example.com` is the R2 custom domain of the `registry` bucket, so it serves object keys
from the bucket root. If the storage driver sets `rootdirectory`, add it to `baseurl` (for
example `https://cdn.example.com/myroot`), because `redirect` does not add it.

The matching Cloudflare WAF rule, with action `block`:

```
(http.host eq "cdn.example.com"
 and not is_timed_hmac_valid_v0("<secret>", http.request.uri, 3600, http.request.timestamp.sec, 8, "s"))
```

`8` is the length of the separator before the token, `len(param) + 2`: `?verify=` with
`redirect`, or `&verify=` with `rewrite`. With a custom `param`, such as `tok`, use `5`.
