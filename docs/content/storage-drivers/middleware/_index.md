---
description: Explains how to use storage middleware
keywords: registry, on-prem, images, tags, repository, distribution, storage drivers, advanced
title: Storage middleware
---

This document describes the registry storage middleware.

## Provided middleware

This storage driver package comes bundled with several middleware options:

- [cloudflarehmac](cloudflarehmac): Appends a Cloudflare timed-HMAC token to the URL returned by the storage driver.
- cloudfront
- redirect
- [rewrite](rewrite): Partially rewrites the URL returned by the storage driver.
