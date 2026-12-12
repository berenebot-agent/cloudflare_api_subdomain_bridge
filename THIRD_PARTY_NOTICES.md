# Third-party notices

Cloudflare Subdomain Bridge is distributed under the [MIT License](LICENSE).
This file lists only the third-party components that **ship in the release
image** published to `ghcr.io/dellarb/cloudflare_api_subdomain_bridge`. Build
stages, test tooling and CI images are not shipped; see
[Not shipped in the image](#not-shipped-in-the-image).

## Summary

| Component | Version / origin | License | Link |
| --- | --- | --- | --- |
| SQLite (`libsqlite3-0`) | 3.40.1 (Debian bookworm; copied from the builder) | Public domain | [sqlite.org/copyright](https://www.sqlite.org/copyright.html) |
| `ca-certificates` (Mozilla CA bundle) | Debian bookworm (copied from the builder) | MPL-2.0 for the bundle; individual CA policies vary | [MPL-2.0](https://www.mozilla.org/en-US/MPL/2.0/) |
| Google distroless base (`gcr.io/distroless/base-debian12`) | Debian 12; Google rebuilds daily | Apache-2.0 for distroless; mixed DFSG licences (GPL, LGPL, BSD, MIT, …) for the included Debian packages | [distroless](https://github.com/GoogleContainerTools/distroless) |

The runtime image is built on Google's distroless base, which Google rebuilds
daily from Debian 12 packages, so the exact set of Debian packages and their
versions in a given image is whatever that day's rebuild contained. The
authoritative list and licence texts for a specific image are in
`/usr/share/doc/*/copyright` inside the container.

## Go modules

There are none. `go.mod` declares no dependencies, `go.sum` does not exist, and
the bridge is built from the Go standard library plus cgo bindings to the
system SQLite library. No third-party Go module source is compiled into the
binary.

## Frontend assets

None are vendored. The administrative UI in `cmd/bridge/admin/` (`index.html`,
`admin.css`, `admin.js`) and the API reference page `cmd/bridge/docs.html` are
original project work, written by hand with no bundled framework, no
`node_modules`, no minified third-party JavaScript and no webfonts. They are
embedded into the binary with `go:embed`.

## SQLite

The bridge links the Debian-packaged SQLite shared library rather than vendoring
an amalgamation. SQLite is in the public domain: the authors disclaim copyright
and grant an irrevocable, worldwide, royalty-free licence, with the express
blessing that "anyone is free to copy, modify, publish, use, compile, sell, or
distribute" it in source or binary form. Nothing imposes obligations that flow
through to this project or to operators. The Debian packaging is separately
licensed under the terms recorded in its `copyright` file.

## Distroless base image

The runtime image uses Google's distroless `base-debian12` image (Apache-2.0),
which assembles a minimal glibc filesystem from Debian 12 packages. Those
packages are distributed under the Debian Free Software Guidelines. Each
package carries its own licence in `/usr/share/doc/<package>/copyright`; the
Debian base distribution metadata is covered by the [Debian Social
Contract](https://www.debian.org/social_contract) and its licence texts are
aggregated in `/usr/share/common-licenses/` inside the image. Redistributing a
modified image means redistributing those packages' notices; the unmodified
image from Google keeps them in place.

## Not shipped in the image

Listed for completeness so it is clear they impose no distribution obligation
on a released image:

- `golang:1.26-bookworm` — build stage only; discarded from the final image.
- `libsqlite3-dev`, `apt-get`, and other build-time packages — build stage only.
- `python3` and the standard library used by `make_spec.py` — a maintainer tool
  run outside the image to regenerate `cmd/bridge/openapi.json` (PSF-2.0).
- `tests/docker/smoke.sh`, `tests/live/acceptance.py` and the
  `cloudflare-go.sh` wrapper — test and development tooling, not part of the
  runtime artifact.
