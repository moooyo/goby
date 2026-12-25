# Third-party notices

Status: **INCOMPLETE; external distribution is not approved**. Audited against
live manifests (`go.mod`, `cmd/goby-media-worker/Cargo.toml` + `Cargo.lock`,
`web/package.json`, `web/player/package.json`, `web/admin/package.json`,
`web/package-lock.json`, and `scripts/build-audio-wasm.sh`) on 2026-12-25.
Goby's own project license has not been selected. This file neither creates a
project license nor grants rights to distribute Goby.

Preserved exact-version third-party legal texts collected in earlier audits
remain under [third_party/licenses](third_party/licenses/). Retain those files
with this index. Their original copyright statements and terms are
authoritative; the SPDX-style identifiers below are declared/evidenced labels,
not replacements for the authoritative texts. Where a dependency has been added
or bumped since the earlier collection, its exact-version legal text is marked
as **pending collection** rather than substituting another version's text.

## Go module notices (`go.mod`)

All 26 current `go.mod` requirements (8 direct, 18 indirect) for Go `1.27.1`:

| Module | Version | Requirement | Declared / evidenced license | Preserved legal text |
| --- | --- | --- | --- | --- |
| github.com/aws/aws-sdk-go-v2 | v1.49.1 | direct | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/config | v1.33.30 | direct | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/credentials | v1.21.11 | direct | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/s3 | v1.118.1 | direct | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/smithy-go | v1.29.0 | direct | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/coder/websocket | v1.8.16 | direct | ISC | Pending exact-version collection (prior `v1.8.15` text not substituted) |
| github.com/jackc/pgx/v5 | v5.11.0 | direct | MIT | [LICENSE](third_party/licenses/go/github.com/jackc/pgx/v5@v5.11.0/LICENSE) |
| golang.org/x/crypto | v0.57.0 | direct | BSD-3-Clause | [LICENSE](third_party/licenses/go/golang.org/x/crypto@v0.57.0/LICENSE); [PATENTS](third_party/licenses/go/golang.org/x/crypto@v0.57.0/PATENTS) |
| github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream | v1.7.30 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/feature/ec2/imds | v1.20.13 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/internal/configsources | v1.5.16 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 | v2.8.16 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/internal/v4a | v1.5.16 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding | v1.13.28 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/internal/checksum | v1.11.17 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/internal/presigned-url | v1.14.16 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/internal/s3shared | v1.20.16 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/signin | v1.15.0 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/sso | v1.40.0 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/ssooidc | v1.45.0 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/aws/aws-sdk-go-v2/service/sts | v1.56.1 | indirect | Apache-2.0 | Pending exact-version collection under `third_party/licenses/go/` |
| github.com/jackc/pgpassfile | v1.0.0 | indirect | MIT | [LICENSE](third_party/licenses/go/github.com/jackc/pgpassfile@v1.0.0/LICENSE) |
| github.com/jackc/pgservicefile | v0.0.0-20240606120523-5a60cdf6a761 | indirect | MIT | [LICENSE](third_party/licenses/go/github.com/jackc/pgservicefile@v0.0.0-20240606120523-5a60cdf6a761/LICENSE) |
| github.com/jackc/puddle/v2 | v2.2.2 | indirect | MIT | [LICENSE](third_party/licenses/go/github.com/jackc/puddle/v2@v2.2.2/LICENSE) |
| golang.org/x/sync | v0.23.0 | indirect | BSD-3-Clause | [LICENSE](third_party/licenses/go/golang.org/x/sync@v0.23.0/LICENSE); [PATENTS](third_party/licenses/go/golang.org/x/sync@v0.23.0/PATENTS) |
| golang.org/x/text | v0.42.0 | indirect | BSD-3-Clause | [LICENSE](third_party/licenses/go/golang.org/x/text@v0.42.0/LICENSE); [PATENTS](third_party/licenses/go/golang.org/x/text@v0.42.0/PATENTS) |

## Go toolchain and runtime

Go `1.27.1` standard library and runtime notices are preserved at
[LICENSE](third_party/licenses/go/runtime/go1.27.1.linux-amd64/LICENSE),
[PATENTS](third_party/licenses/go/runtime/go1.27.1.linux-amd64/PATENTS), and
[VERSION](third_party/licenses/go/runtime/go1.27.1.linux-amd64/VERSION).

## Rust media worker crates (`cmd/goby-media-worker`)

The Rust workspace (`goby-video-worker` and `goby-cpu-worker`) locks two direct
external crates (`serde` and `serde_json`) and nine transitive crates in
`cmd/goby-media-worker/Cargo.lock`:

| Crate | Version | Scope | Declared license | Preserved legal text |
| --- | --- | --- | --- | --- |
| serde | 1.0.230 | direct | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| serde_json | 1.0.157 | direct | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| itoa | 1.0.19 | transitive | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| memchr | 2.8.4 | transitive | Unlicense OR MIT | Pending exact-version collection under `third_party/licenses/rust/` |
| proc-macro2 | 1.0.107 | build/proc-macro | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| quote | 1.0.47 | build/proc-macro | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| serde_core | 1.0.230 | transitive | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| serde_derive | 1.0.230 | build/proc-macro | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| syn | 3.0.10 | build/proc-macro | MIT OR Apache-2.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| unicode-ident | 1.0.27 | build/proc-macro | (MIT OR Apache-2.0) AND Unicode-3.0 | Pending exact-version collection under `third_party/licenses/rust/` |
| zmij | 1.0.23 | transitive | MIT | Pending exact-version collection under `third_party/licenses/rust/` |

In OCI builds (`deploy/oci/Dockerfile`), `goby-video-worker` and
`goby-cpu-worker` dynamically link Debian Trixie system libraries (`libavformat`,
`libavcodec`, `libavutil`, `libswresample`, `libswscale`, `libplacebo`,
`libass`, `libvulkan`, `libva`, `libdrm`, `libharfbuzz-subset`, `libwoff2enc`,
plus optional Mesa/Intel GPU drivers in `runtime-gpu`). Those libraries are not
vendored in git; redistributing built OCI images requires collecting exact
Debian package copyright/license bundles for the built image layer.

## Web Player and Web Admin dependencies (`web/`)

Both SPAs use static native CSS without MUI, Emotion, or Babel. Current locked
production dependencies from `web/player/package.json`, `web/admin/package.json`,
and `web/package-lock.json`:

| Package | Version | Workspace / class | Declared license | Preserved legal text |
| --- | --- | --- | --- | --- |
| react | 19.2.8 | player, admin (production) | MIT | [LICENSE](third_party/licenses/npm/react@19.2.8/LICENSE) |
| react-dom | 19.2.8 | player, admin (production) | MIT | [LICENSE](third_party/licenses/npm/react-dom@19.2.8/LICENSE) |
| scheduler | 0.27.0 | transitive of `react-dom` (production) | MIT | [LICENSE](third_party/licenses/npm/scheduler@0.27.0/LICENSE) |
| jassub | 2.5.38 | player (production, lazy ASS/SSA WASM renderer) | LGPL-2.1-or-later AND (FTL OR GPL-2.0-or-later) AND MIT AND MIT-Modern-Variant AND ISC AND NTP AND Zlib AND BSL-1.0 | Pending exact-version collection under `third_party/licenses/npm/` |
| abslink | 1.3.1 | transitive of `jassub` (production) | Apache-2.0 | Pending exact-version collection under `third_party/licenses/npm/` |
| lfa-ponyfill | 1.1.1 | transitive of `jassub` (production) | MIT | Pending exact-version collection under `third_party/licenses/npm/` |
| rvfc-polyfill | 1.0.8 | transitive of `jassub` (production) | GPL-3.0 | Pending exact-version collection under `third_party/licenses/npm/` (see unresolved scope) |
| throughput | 1.0.2 | transitive of `jassub` (production) | MIT | Pending exact-version collection under `third_party/licenses/npm/` |
| @fontsource-variable/league-gothic | 5.3.0 | player (production, self-hosted WOFF2) | OFL-1.1 | Pending exact-version collection under `third_party/licenses/npm/` |
| @fontsource/ibm-plex-mono | 5.3.0 | player, admin (production, self-hosted WOFF2) | OFL-1.1 | Pending exact-version collection under `third_party/licenses/npm/` |

Direct and primary development/build dependencies in `web/package.json` and
`web/package-lock.json` (not shipped in runtime bundles):

| Package | Version | Lock class | Declared license | Preserved legal text |
| --- | --- | --- | --- | --- |
| @playwright/test | 1.63.0 | development | Apache-2.0 | [LICENSE](third_party/licenses/npm/@playwright/test@1.63.0/LICENSE); [NOTICE](third_party/licenses/npm/@playwright/test@1.63.0/NOTICE) |
| @types/node | 22.20.8 | development | MIT | Pending exact-version collection under `third_party/licenses/npm/` |
| @types/react | 19.2.18 | development | MIT | [LICENSE](third_party/licenses/npm/@types/react@19.2.18/LICENSE) |
| @types/react-dom | 19.2.7 | development | MIT | [LICENSE](third_party/licenses/npm/@types/react-dom@19.2.7/LICENSE) |
| @vitejs/plugin-react | 6.1.1 | development | MIT | [LICENSE](third_party/licenses/npm/@vitejs/plugin-react@6.1.1/LICENSE) |
| detect-libc | 2.1.2 | development | Apache-2.0 | [LICENSE](third_party/licenses/npm/detect-libc@2.1.2/LICENSE) |
| fdir | 6.5.0 | development | MIT | [LICENSE](third_party/licenses/npm/fdir@6.5.0/LICENSE) |
| lightningcss | 1.33.0 | development | MPL-2.0 | [LICENSE](third_party/licenses/npm/lightningcss@1.33.0/LICENSE) |
| picocolors | 1.1.1 | development | ISC | [LICENSE](third_party/licenses/npm/picocolors@1.1.1/LICENSE) |
| picomatch | 4.0.7 | development | MIT | [LICENSE](third_party/licenses/npm/picomatch@4.0.7/LICENSE) |
| playwright | 1.63.0 | development | Apache-2.0 | [LICENSE](third_party/licenses/npm/playwright@1.63.0/LICENSE); [NOTICE](third_party/licenses/npm/playwright@1.63.0/NOTICE); [ThirdPartyNotices.txt](third_party/licenses/npm/playwright@1.63.0/ThirdPartyNotices.txt) |
| playwright-core | 1.63.0 | development | Apache-2.0 | [LICENSE](third_party/licenses/npm/playwright-core@1.63.0/LICENSE); [NOTICE](third_party/licenses/npm/playwright-core@1.63.0/NOTICE); [ThirdPartyNotices.txt](third_party/licenses/npm/playwright-core@1.63.0/ThirdPartyNotices.txt) |
| postcss | 8.5.35 | development | MIT | Pending exact-version collection under `third_party/licenses/npm/` |
| rolldown | 1.2.19 | development | MIT | Pending exact-version collection under `third_party/licenses/npm/` |
| tinyglobby | 0.2.17 | development | MIT | [LICENSE](third_party/licenses/npm/tinyglobby@0.2.17/LICENSE) |
| typescript | 7.0.2 | development | Apache-2.0 | [LICENSE](third_party/licenses/npm/typescript@7.0.2/LICENSE); [NOTICE.txt](third_party/licenses/npm/typescript@7.0.2/NOTICE.txt) |
| vite | 8.2.4 | development | MIT | Pending exact-version collection under `third_party/licenses/npm/` |

## Embedded WebAssembly audio module (`goby_audio.wasm`)

`web/player/src/assets/wasm/goby_audio.{mjs,wasm}` is compiled by
[scripts/build-audio-wasm.sh](scripts/build-audio-wasm.sh) from
[web/player/wasm/goby_audio_wasm.c](web/player/wasm/goby_audio_wasm.c) linked
against upstream **FFmpeg 7.1.1** (`libavcodec`, `libavutil`, `libswresample`)
using Emscripten (`emscripten/emsdk:7.0.5`).

- **FFmpeg configuration:** LGPL-2.1-or-later build (neither `--enable-gpl` nor
  `--enable-nonfree` is passed); trimmed via `--disable-everything` strictly to
  decoders `truehd`, `mlp`, `dca`, `ac3`, `eac3` and encoder `flac`.
- **Distribution obligations:** Distributing `goby_audio.{mjs,wasm}` (including
  inside `-tags embed_ui` binaries or OCI images) triggers LGPL-2.1-or-later
  requirements: preserve FFmpeg copyright notices and the complete LGPL-2.1
  license text, provide exact FFmpeg 7.1.1 source correspondence (or written
  offer), and retain rebuild/relinking instructions (`scripts/build-audio-wasm.sh`
  and `web/player/wasm/goby_audio_wasm.c`).

## Explicit unresolved scope

1. **Goby project license:** No project license has been selected or created.
   The project owner's licensing decision is required before external
   distribution.
2. **Exact-version Go legal texts:** Collect exact-version `LICENSE`/`NOTICE`
   files under `third_party/licenses/go/` for `github.com/aws/aws-sdk-go-v2/*`,
   `github.com/aws/smithy-go@v1.29.0`, and `github.com/coder/websocket@v1.8.16`.
3. **Exact-version Rust legal texts:** Collect exact-version license texts under
   `third_party/licenses/rust/` for all 11 external crates locked in
   `cmd/goby-media-worker/Cargo.lock` (`serde`, `serde_json`, and transitive
   dependencies).
4. **Web runtime & copyleft review (`jassub`, `rvfc-polyfill`, fonts):** Collect
   exact-version legal texts for `jassub@2.5.38`, its transitive dependencies
   (`abslink`, `lfa-ponyfill`, `rvfc-polyfill`, `throughput`), and the current
   Fontsource packages (`@fontsource-variable/league-gothic@5.3.0`,
   `@fontsource/ibm-plex-mono@5.3.0`). Note that `jassub`'s transitive
   dependency `rvfc-polyfill@1.0.8` declares `GPL-3.0`; resolve or confirm
   bundle exclusion/compatibility before any external distribution.
5. **FFmpeg 7.1.1 WASM LGPL bundle:** Preserve FFmpeg 7.1.1's `COPYING.LGPLv2.1`,
   `LICENSE.md`, and `CREDITS` alongside Emscripten runtime notices, and verify
   complete LGPL-2.1-or-later compliance before publishing binaries containing
   `goby_audio.wasm`.
6. **OCI runtime packaging:** Built container images include Debian Trixie
   system packages (FFmpeg shared libraries, `libplacebo`, `libass`, `libva`,
   `libharfbuzz-subset`, `libwoff1`, optional Mesa/Intel drivers) and pair with
   `postgres:17-bookworm`. Publishing prebuilt OCI images requires an image-level
   SBOM and exact Debian copyright notices, plus independent codec/patent review.

No missing notice was invented or substituted from an alternate version.
