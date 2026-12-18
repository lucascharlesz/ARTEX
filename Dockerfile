# syntax=docker/dockerfile:1
#
# Multi-stage build: `docker compose up -d --build` (or `docker build .`) produces
# the complete image from source. No prebuilt binary in the build context is needed,
# so a fresh `git clone` builds — dist/ is git-ignored and is no longer required.
#
#   frontend (web) -> Go binary with embedded UI (build) -> runtime image
#
# The Go binary is produced by build.sh with the same flags the release workflow's
# binaries job uses, so the image binary and the published release binary come from
# one source.

# ---------------------------------------------------------------- frontend ---
# Pinned to the Node 22 line the CI/release workflows use. On the build platform
# only; the frontend static export is architecture-independent.
FROM --platform=$BUILDPLATFORM node:22-bookworm-slim@sha256:bb1bfa8eeb0ecbb463fc52f1b689d147b73f53cc57ab6cf0d22eb27504e27070 AS web
ENV NEXT_TELEMETRY_DISABLED=1
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
# Cache mounts keep npm, Next.js and Go caches between builds, so an update
# recompiles only what changed. They are not part of the image.
RUN --mount=type=cache,target=/root/.npm npm ci --ignore-scripts
COPY web/ ./
RUN --mount=type=cache,target=/src/web/.next/cache npm run build:static

# ------------------------------------------------------------- Go binary ---
# Pinned to the exact Go release go.mod requires. The official image sets
# GOTOOLCHAIN=local, so a floating 1.26 tag that lags go.mod fails the build;
# bump this together with the go line in go.mod. The binary is CGO-free, so this
# stage runs on the build platform and cross-compiles to $TARGETARCH without QEMU.
FROM --platform=$BUILDPLATFORM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Reuse the frontend built above; build.sh skips its own frontend step.
COPY --from=web /src/web/out ./server/webui/dist
ARG ARTEX_VERSION=dev
ARG ARTEX_REVISION=
ARG TARGETOS
ARG TARGETARCH
# Same flags as the release binaries job (ARTEX_COMPRESS=0, -trimpath,
# -X main.version), driven through build.sh so there is one build path.
RUN --mount=type=cache,target=/root/.cache/go-build \
    ARTEX_SKIP_FRONTEND=1 \
    ARTEX_SKIP_NPM_CI=1 \
    ARTEX_COMPRESS=0 \
    ARTEX_OUTPUT=/out/artex \
    ARTEX_BUILD_VERSION="${ARTEX_VERSION}" \
    ARTEX_REVISION="${ARTEX_REVISION}" \
    bash ./build.sh --target "${TARGETOS:-linux}/${TARGETARCH:-amd64}"

# --------------------------------------------------------------- bbot tools ---
# Release binaries for the bbot modules ARTEX runs (gowitness, fingerprintx,
# legba; see the bbot step in the runtime stage). bbot would download each one
# itself, unverified; here each is pinned to the version bbot 3.1.0's module
# config names and to a per-architecture digest written in this file, for the
# reason given at the tools stage. bbot's nuclei module runs the nuclei from the
# tools stage, which is the same v3.11.1.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS bbot-tools
ARG TARGETARCH
ARG GOWITNESS_VERSION=3.1.1
ARG GOWITNESS_SHA256_AMD64=57b3188e24782c27fdf72493ce599537efd3187d03b80f8afe733c72d68c5517
ARG GOWITNESS_SHA256_ARM64=a24284b4df4ea94a34edc55232b5d102555dcd01c73b1eb950ac4e304f753784
ARG FINGERPRINTX_VERSION=v1.1.4
ARG FINGERPRINTX_SHA256_AMD64=28be7f208fcef4fa58a37cec4ab09a520551235b27304efc6b2719a162350512
ARG FINGERPRINTX_SHA256_ARM64=00540e8f7cc5f0d7ab22a4108869946af47322458dd630b77dfb377a95b600d8
ARG LEGBA_VERSION=1.1.1
ARG LEGBA_SHA256_AMD64=7a01c975e5329e8f819ca552b9b734102ffbd30f1b6f7739b1cf1108a22eb096
ARG LEGBA_SHA256_ARM64=dd50d37f1d6d7c4e64460816b46d5790223c6a4583fa2230da7bd506f272d9e0
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git unzip \
    && rm -rf /var/lib/apt/lists/*
RUN set -eux; \
    case "${TARGETARCH:-amd64}" in \
      amd64) GO_ARCH=amd64; LEGBA_ARCH=x86_64; \
             GOWITNESS_SUM="$GOWITNESS_SHA256_AMD64"; FINGERPRINTX_SUM="$FINGERPRINTX_SHA256_AMD64"; \
             LEGBA_SUM="$LEGBA_SHA256_AMD64" ;; \
      arm64) GO_ARCH=arm64; LEGBA_ARCH=arm64; \
             GOWITNESS_SUM="$GOWITNESS_SHA256_ARM64"; FINGERPRINTX_SUM="$FINGERPRINTX_SHA256_ARM64"; \
             LEGBA_SUM="$LEGBA_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    mkdir -p /out; \
    fetch() { base="$1"; asset="$2"; want="$3"; name="$4"; \
      rm -rf /tmp/t; mkdir -p /tmp/t/x; \
      curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "$base/$asset" -o "/tmp/t/$asset"; \
      if [ -z "$want" ]; then echo "no pinned digest for $asset" >&2; exit 1; fi; \
      got="$(sha256sum "/tmp/t/$asset" | cut -d' ' -f1)"; \
      if [ "$want" != "$got" ]; then echo "checksum mismatch for $asset: want $want got $got" >&2; exit 1; fi; \
      case "$asset" in *.tar.gz) tar -xzf "/tmp/t/$asset" -C /tmp/t/x ;; *) cp "/tmp/t/$asset" "/tmp/t/x/$name" ;; esac; \
      find /tmp/t/x -type f -name "$name" -exec install -m 0755 {} /out/ \; ; \
      [ -x "/out/$name" ] || { echo "$name not found in $asset" >&2; exit 1; }; \
      rm -rf /tmp/t; }; \
    gh="https://github.com"; \
    fetch "$gh/sensepost/gowitness/releases/download/$GOWITNESS_VERSION" \
      "gowitness-${GOWITNESS_VERSION}-linux-${GO_ARCH}" "$GOWITNESS_SUM" gowitness; \
    fetch "$gh/praetorian-inc/fingerprintx/releases/download/$FINGERPRINTX_VERSION" \
      "fingerprintx_${FINGERPRINTX_VERSION#v}_linux_${GO_ARCH}.tar.gz" "$FINGERPRINTX_SUM" fingerprintx; \
    fetch "$gh/evilsocket/legba/releases/download/$LEGBA_VERSION" \
      "legba-${LEGBA_VERSION}-linux-${LEGBA_ARCH}.tar.gz" "$LEGBA_SUM" legba

# ------------------------------------------------------- third-party tools ---
# Web-recon toolbox (drost-community take 1, #100): pinned release binaries, staged
# on the build platform and copied into /usr/local/bin of the runtime image so hunt
# workers can run them directly through their Bash tool. Versions pinned per tool;
# upgrade deliberately.
#
# Every archive is verified against a SHA-256 written down here, per asset and per
# architecture, not against the *_checksums.txt of its own GitHub release. Checking
# against that file catches a corrupted or swapped download and a moved tag, but the
# digest and the artifact it describes come from the same publisher and the same
# release: a replacement asset and a replacement checksums file agree with each
# other and the build passes. Pinning the digest here moves that decision out of the
# build, so a swapped asset fails unless the diff that swaps it also changes the
# digest a reviewer reads.
#
# Cost: a version bump is now three edits (the version ARG and the two digests), and
# a publisher re-uploading an asset under the same tag breaks the build until the
# digest is bumped on purpose. That is the trade: the build stops trusting the
# channel it downloads from.
#
# sqlmap has no release binaries: it is a shallow clone of a pinned tag, checked
# against the expected commit, which is the same idea.
FROM --platform=$BUILDPLATFORM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS tools
ARG TARGETARCH
ARG NUCLEI_VERSION=v3.11.1
ARG NUCLEI_SHA256_AMD64=ea63d4ae232808cd7c6bc00d0142428e231fab59dae01042246097d195835ab6
ARG NUCLEI_SHA256_ARM64=8044e3d9768ba0a744b2872c1a87e813006f013da97ca9f50f7661a4203bec07
ARG HTTPX_VERSION=v1.12.0
ARG HTTPX_SHA256_AMD64=9d8439e8b6c9aa7d1e2314817a392e00d5178da3af5652f7475f88868f418f76
ARG HTTPX_SHA256_ARM64=fd7b123c1dfbc3d69f19f524e4eebcd6ec06b9a6cbd56813c76f11645197331e
ARG SUBFINDER_VERSION=v2.17.0
ARG SUBFINDER_SHA256_AMD64=a39c3e5c7a26ef3c430915c4d6cbf7716a00f26769a75e9405aba796142eba37
ARG SUBFINDER_SHA256_ARM64=24913d49dddc1d3a5e99a4a7580da5be980959b9415b96f52c4f7f4124392190
ARG KATANA_VERSION=v1.8.0
ARG KATANA_SHA256_AMD64=cb027ae99d0757061b70c07a15c7a80f62c5a535ab52c4a329f80c4b0a7309d2
ARG KATANA_SHA256_ARM64=80e269210727a855511ffac8dfb01297b2344742acec71a35e8ba4a67a90f0f2
ARG FFUF_VERSION=v2.3.0
ARG FFUF_SHA256_AMD64=b2a3c725fcb9da175159682f54d6e9149f2905b00d84d155e7efc5d599975ceb
ARG FFUF_SHA256_ARM64=e2d712615d53da797ee929006e41f2df5a7960a5353133db9c150ddaa22ae4e8
ARG DALFOX_VERSION=v3.2.4
ARG DALFOX_SHA256_AMD64=c11cfd2f8261973f0a2a2a1eba5a147ce77712a29acfa6343f9847fb8bb7eca2
ARG DALFOX_SHA256_ARM64=fd56b0b7da2d06868cd73b504f41d21314629feffcd5bdc97718db1c9dd2fa70
ARG SQLMAP_VERSION=1.9.9
ARG SQLMAP_COMMIT=cceda39208b5aad478de2c3f731df4239d9881f6
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl git unzip \
    && rm -rf /var/lib/apt/lists/*
RUN set -eux; \
    case "${TARGETARCH:-amd64}" in \
      amd64) PD_ARCH=amd64; FFUF_ARCH=amd64; DALFOX_ARCH=x86_64; \
             NUCLEI_SUM="$NUCLEI_SHA256_AMD64"; HTTPX_SUM="$HTTPX_SHA256_AMD64"; \
             SUBFINDER_SUM="$SUBFINDER_SHA256_AMD64"; KATANA_SUM="$KATANA_SHA256_AMD64"; \
             FFUF_SUM="$FFUF_SHA256_AMD64"; DALFOX_SUM="$DALFOX_SHA256_AMD64" ;; \
      arm64) PD_ARCH=arm64; FFUF_ARCH=arm64; DALFOX_ARCH=aarch64; \
             NUCLEI_SUM="$NUCLEI_SHA256_ARM64"; HTTPX_SUM="$HTTPX_SHA256_ARM64"; \
             SUBFINDER_SUM="$SUBFINDER_SHA256_ARM64"; KATANA_SUM="$KATANA_SHA256_ARM64"; \
             FFUF_SUM="$FFUF_SHA256_ARM64"; DALFOX_SUM="$DALFOX_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    mkdir -p /out; \
    fetch() { base="$1"; asset="$2"; want="$3"; name="$4"; \
      rm -rf /tmp/t; mkdir -p /tmp/t/x; \
      curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "$base/$asset" -o "/tmp/t/$asset"; \
      if [ -z "$want" ]; then echo "no pinned digest for $asset" >&2; exit 1; fi; \
      got="$(sha256sum "/tmp/t/$asset" | cut -d' ' -f1)"; \
      if [ "$want" != "$got" ]; then echo "checksum mismatch for $asset: want $want got $got" >&2; exit 1; fi; \
      case "$asset" in *.zip) unzip -q "/tmp/t/$asset" -d /tmp/t/x ;; *) tar -xzf "/tmp/t/$asset" -C /tmp/t/x ;; esac; \
      find /tmp/t/x -type f -name "$name" -exec install -m 0755 {} /out/ \; ; \
      [ -x "/out/$name" ] || { echo "$name not found in $asset" >&2; exit 1; }; \
      rm -rf /tmp/t; }; \
    gh="https://github.com"; \
    fetch "$gh/projectdiscovery/nuclei/releases/download/$NUCLEI_VERSION" \
      "nuclei_${NUCLEI_VERSION#v}_linux_${PD_ARCH}.zip" "$NUCLEI_SUM" nuclei; \
    fetch "$gh/projectdiscovery/httpx/releases/download/$HTTPX_VERSION" \
      "httpx_${HTTPX_VERSION#v}_linux_${PD_ARCH}.zip" "$HTTPX_SUM" httpx; \
    fetch "$gh/projectdiscovery/subfinder/releases/download/$SUBFINDER_VERSION" \
      "subfinder_${SUBFINDER_VERSION#v}_linux_${PD_ARCH}.zip" "$SUBFINDER_SUM" subfinder; \
    fetch "$gh/projectdiscovery/katana/releases/download/$KATANA_VERSION" \
      "katana_${KATANA_VERSION#v}_linux_${PD_ARCH}.zip" "$KATANA_SUM" katana; \
    fetch "$gh/ffuf/ffuf/releases/download/$FFUF_VERSION" \
      "ffuf_${FFUF_VERSION#v}_linux_${FFUF_ARCH}.tar.gz" "$FFUF_SUM" ffuf; \
    fetch "$gh/hahwul/dalfox/releases/download/$DALFOX_VERSION" \
      "dalfox-${DALFOX_VERSION}-linux-${DALFOX_ARCH}-musl.tar.gz" "$DALFOX_SUM" dalfox; \
    git clone --quiet --depth 1 --branch "$SQLMAP_VERSION" https://github.com/sqlmapproject/sqlmap /opt/sqlmap; \
    commit="$(git -C /opt/sqlmap rev-parse HEAD)"; \
    if [ "$commit" != "$SQLMAP_COMMIT" ]; then echo "sqlmap commit mismatch: want $SQLMAP_COMMIT got $commit" >&2; exit 1; fi; \
    rm -rf /opt/sqlmap/.git

# -------------------------------------------------------- nuclei templates ---
# nuclei ships no templates in the binary: on first run it clones
# projectdiscovery/nuclei-templates into $HOME/nuclei-templates. Where the process
# cannot reach github.com that install fails softly — it logs "nuclei-templates are
# not installed, installing...", then "no templates found in path", and exits 0, so a
# scan starts with an empty template set and looks like a broken tool. That is the
# normal case behind an egress allowlist, and the case for every agent-run scan: the
# executor's HOME is /app/data/exec-home, not the root-owned home the image is
# built with. Bake the set at a fixed path instead, and point nuclei at it with
# NUCLEI_TEMPLATES_DIR in the runtime stage, so the lookup does not depend on HOME or
# on which user the process runs as. Tag and commit are both pinned and asserted: a
# moved tag fails the build rather than silently changing the template set.
ARG NUCLEI_TEMPLATES_VERSION=v10.5.1
ARG NUCLEI_TEMPLATES_COMMIT=79fb682760ab3d5b0e22afbb44709353cbebf023
RUN set -eux; \
    git clone --quiet --depth 1 --branch "$NUCLEI_TEMPLATES_VERSION" \
      https://github.com/projectdiscovery/nuclei-templates /opt/nuclei-templates; \
    commit="$(git -C /opt/nuclei-templates rev-parse HEAD)"; \
    if [ "$commit" != "$NUCLEI_TEMPLATES_COMMIT" ]; then echo "nuclei-templates commit mismatch: want $NUCLEI_TEMPLATES_COMMIT got $commit" >&2; exit 1; fi; \
    rm -rf /opt/nuclei-templates/.git; \
    count="$(find /opt/nuclei-templates -name '*.yaml' | wc -l)"; \
    echo "baked nuclei templates: $count"; \
    test "$count" -gt 10000

# ---------------------------------------------------- playwright browsers ---
# The Chromium builds the Playwright packages in the runtime stage launch, copied
# from Microsoft's Playwright image pinned by its multi-arch index digest rather
# than fetched by `playwright install` from Playwright's CDN, which offers no
# checksum we control (see the tools stage for why digests live here). The tag
# follows PLAYWRIGHT_VERSION (server/playwright_pins_test.go checks it); the
# revisions are the ones every playwright-core in deploy/playwright-tools expects
# (browsers.json), and the runtime stage proves that offline. The image ships its
# browsers world-writable, so the copy drops group and other write.
FROM mcr.microsoft.com/playwright:v1.65.1-noble@sha256:1507cbfc550a63a6b7396791ca4f00df17beb56342d2447b3f106c306f525579 AS playwright-browsers
ARG PLAYWRIGHT_CHROMIUM_REVISION=1255
ARG PLAYWRIGHT_FFMPEG_REVISION=1013
RUN set -eux; \
    mkdir /out; \
    for d in "chromium-${PLAYWRIGHT_CHROMIUM_REVISION}" "chromium_headless_shell-${PLAYWRIGHT_CHROMIUM_REVISION}" "ffmpeg-${PLAYWRIGHT_FFMPEG_REVISION}"; do \
      test -f "/ms-playwright/$d/INSTALLATION_COMPLETE"; \
      cp -a "/ms-playwright/$d" /out/; \
    done; \
    chown -R 0:0 /out; \
    chmod -R go-w /out

# ---------------------------------------------------------------- runtime ---
FROM python:3.12-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64
ARG TARGETARCH
# Common tools: ripgrep / curl / vim, plus a set of recon staples (add/remove as needed).
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip xz-utils \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap \
      arp-scan arping fping iproute2 netdiscover net-tools nfs-common \
      python3-impacket python3-paramiko python3-scapy rpcbind sqlite3 xxd \
      hashcat hydra john ncrack openssh-client ssh-audit sshpass \
    && rm -rf /var/lib/apt/lists/*
# Python packages needed by agent-generated scripts
# (hash-pinned: requirements-runtime.lock is installed with --require-hashes)
COPY requirements-runtime.lock /tmp/requirements-runtime.lock
RUN pip install --no-cache-dir --break-system-packages --require-hashes -r /tmp/requirements-runtime.lock \
    && rm -f /tmp/requirements-runtime.lock
# Node 22 from the official nodejs.org tarball: bookworm's apt nodejs is 18,
# Playwright requires >=20, and 20 is end-of-life. 22 matches the CI and release
# workflows. Verified against a digest pinned here rather than against the fetched
# SHASUMS256.txt, for the reason given at the tools stage.
ARG NODE_VERSION=22.23.4
ARG NODE_SHA256_AMD64=1805bcd35e6815559bd2eb97db438d3fdb0eb3a5e6a977b7c1badca76337e9ce
ARG NODE_SHA256_ARM64=6287aa46b6c375d816e63ae66d024fbbfd70404825aabdfdf898a970871d2f4b
RUN set -eux; \
    case "${TARGETARCH:-amd64}" in \
      amd64) NODE_ARCH=x64; want="$NODE_SHA256_AMD64" ;; \
      arm64) NODE_ARCH=arm64; want="$NODE_SHA256_ARM64" ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    base="https://nodejs.org/dist/v${NODE_VERSION}"; \
    asset="node-v${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz"; \
    curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "$base/$asset" -o "/tmp/$asset"; \
    [ -n "$want" ] || { echo "no pinned digest for $asset" >&2; exit 1; }; \
    got="$(sha256sum "/tmp/$asset" | cut -d' ' -f1)"; \
    if [ "$want" != "$got" ]; then echo "checksum mismatch for $asset: want $want got $got" >&2; exit 1; fi; \
    tar -xJf "/tmp/$asset" -C /usr/local --strip-components=1 --no-same-owner; \
    rm -f "/tmp/$asset"; \
    node --version; npm --version
# Pinned, checksum-verified recon binaries and the sqlmap checkout from the tools stage,
# plus the baked nuclei template set (see the tools stage for why it is baked).
COPY --from=tools /out/ /usr/local/bin/
COPY --from=tools /opt/sqlmap /opt/sqlmap
COPY --from=tools /opt/nuclei-templates /opt/nuclei-templates
# Bundled ffuf wordlists (curated, offline-first): the agent gets a working
# -w path with no download at runtime, which would fail under an egress
# allowlist. Same files as ./wordlists/ in the checkout and release zips.
COPY wordlists/ /opt/wordlists/
# Read by nuclei in preference to $HOME/nuclei-templates, so root and the executor
# resolve the same set. The directory stays root-owned and world-readable; scans
# never need to write to it. The second variable keeps the set frozen: without it a
# start with network access runs the routine template update against the public
# repository, which rewrites the baked tree (and, on a slow link, adds tens of MB to
# the writable layer for a result the bake already provides).
ENV NUCLEI_TEMPLATES_DIR=/opt/nuclei-templates \
    DISABLE_NUCLEI_TEMPLATES_PUBLIC_DOWNLOAD=true \
    WORDLISTS_DIR=/opt/wordlists \
    FFUF_WORDLISTS_DIR=/opt/wordlists
# -duc is what keeps this a check rather than an update: `nuclei -tl` runs the
# automatic nuclei/templates update check first, so it could replace the pinned set
# with the latest release inside the layer we are about to inspect.
RUN set -eux; \
    ln -s /opt/sqlmap/sqlmap.py /usr/local/bin/sqlmap; \
    nuclei -version >/dev/null; httpx -version; subfinder -version; katana -version; \
    ffuf -V >/dev/null; dalfox --version >/dev/null; sqlmap --version >/dev/null; \
    templates="$(nuclei -tl -silent -duc | wc -l)"; \
    echo "nuclei templates visible at build time: $templates"; \
    test "$templates" -gt 10000; \
    echo "bundled wordlists:"; ls -l /opt/wordlists/; \
    test -f /opt/wordlists/common.txt; \
    test -f /opt/wordlists/api.txt; \
    test -f /opt/wordlists/subdomains.txt; \
    test -f /opt/wordlists/params.txt; \
    wc -l /opt/wordlists/*.txt

# bbot recursive recon orchestrator (#117): blacklanternsecurity/bbot, AGPL-3.0
# (same license as ARTEX; standalone CLI dependency, not linked code). Own venv to
# isolate it from the image python, installed from a fully hashed lock
# (requirements-bbot.lock, 60 packages, generated for CPython 3.12).
#
# Module dependencies are installed here for the modules ARTEX runs
# (skills/bbot-recon), never by bbot itself: pip extras from the hashed
# requirements-bbot-modules.lock; gowitness, fingerprintx and legba from the
# bbot-tools stage; retire.js with `npm ci --ignore-scripts` from
# deploy/bbot/retirejs on the Node installed above; chromium, masscan and medusa
# from Debian. /usr/local/bin/bbot (deploy/bbot/bbot) always passes --no-deps and
# gives each user (root, the executor) a deps home linked to /opt/bbot-deps/tools
# plus the marker for bbot's core-tool check, so no scan installs anything. The
# dry runs below fail the build unless every module's setup succeeds, as root and
# as uid 10001. Modules outside that list get no dependencies.
#
# orjson <= 3.13.0 is unpatched (CVE-2026-111182, CVE-2026-111186,
# CVE-2026-111189). Trail of Bits' meteorjson fork keeps the 3.13 API and fixes
# the reported flaws; meteorjson-orjson installs a .pth import hook so bbot's
# `import orjson` resolves to meteorjson. orjson itself is removed after the
# module dependencies are installed; the assertion below fails the build if the
# hook is not in effect.
#
# OPENSSL_armcap=0 in the dry runs: cryptography's bundled OpenSSL probes CPU
# features at load, and on some arm64 hosts (Apple silicon VMs) that probe dies
# with SIGILL. The dry runs check dependencies, not the host CPU.
ARG BBOT_VERSION=3.1.0
COPY requirements-bbot.lock /tmp/requirements-bbot.lock
COPY requirements-bbot-meteorjson.lock /tmp/requirements-bbot-meteorjson.lock
COPY requirements-bbot-modules.lock /tmp/requirements-bbot-modules.lock
COPY deploy/bbot/retirejs/package.json deploy/bbot/retirejs/package-lock.json /opt/bbot-deps/tools/retirejs/
COPY deploy/bbot/bbot /usr/local/bin/bbot
COPY --from=bbot-tools /out/ /opt/bbot-deps/tools/
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends chromium masscan medusa; \
    rm -rf /var/lib/apt/lists/*; \
    python -m venv /opt/bbot; \
    /opt/bbot/bin/pip install --no-cache-dir --require-hashes -r /tmp/requirements-bbot.lock; \
    /opt/bbot/bin/pip install --no-cache-dir --require-hashes -r /tmp/requirements-bbot-meteorjson.lock; \
    /opt/bbot/bin/pip install --no-cache-dir --require-hashes --no-deps -r /tmp/requirements-bbot-modules.lock; \
    /opt/bbot/bin/pip check; \
    rm -f /tmp/requirements-bbot.lock /tmp/requirements-bbot-meteorjson.lock /tmp/requirements-bbot-modules.lock; \
    /opt/bbot/bin/python -c 'import bbot, sys; assert bbot.__version__ == sys.argv[1], bbot.__version__' "$BBOT_VERSION"; \
    chmod 0755 /usr/local/bin/bbot; \
    tools=/opt/bbot-deps/tools; \
    ln -s /usr/local "$tools/node"; \
    cd "$tools/retirejs"; \
    npm ci --ignore-scripts --omit=optional --no-fund --no-audit; \
    rm -rf /root/.npm; \
    cd /; \
    /opt/bbot/bin/pip uninstall -y orjson; \
    /opt/bbot/bin/python -c 'import orjson, meteorjson; assert orjson is meteorjson, orjson.__file__'; \
    /opt/bbot/bin/python -c 'import mmh3, orjson; from bbot.core.helpers.depsinstaller.installer import DepsInstaller as D; print(mmh3.hash(orjson.dumps(D.CORE_DEPS, option=orjson.OPT_SORT_KEYS)))' >/opt/bbot-deps/core-deps-marker; \
    bbot --version >/dev/null; \
    "$tools/gowitness" version; "$tools/fingerprintx" --help >/dev/null; "$tools/legba" --version; \
    "$tools/node/bin/node" "$tools/retirejs/node_modules/.bin/retire" --version; \
    chromium --version; masscan --version | head -n 3; medusa -V | head -n 1; \
    mods=wafw00f,paramminer_getparams,lightfuzz,sslcert,gowitness,retirejs,fingerprintx,baddns,baddns_direct,baddns_zone,badsecrets,crt_db,legba,medusa; \
    dry() { log="$1"; m="$2"; shift 2; \
      OPENSSL_armcap=0 "$@" --dry-run -t example.com -m "$m" --no-color >"$log" 2>&1 || { cat "$log"; exit 1; }; \
      if grep -qE "Installing|ERRR|CRITICAL|[Ss]etup (hard-|soft-)?failed|[Ff]ailed to (install|set up)" "$log" \
        || ! grep -qE "Setup succeeded for ([0-9]+)/\1 modules" "$log"; then cat "$log"; exit 1; fi; \
      grep -E "Loaded|Setup succeeded" "$log"; }; \
    dry /tmp/bbot-dry-root.log "$mods,portscan" bbot; \
    exec_home="$(mktemp -d)"; chown 10001:10001 "$exec_home"; \
    dry /tmp/bbot-dry-exec.log "$mods" setpriv --reuid=10001 --regid=10001 --clear-groups env HOME="$exec_home" USER=artex-exec bbot; \
    rm -rf "$exec_home" /tmp/bbot-dry-*.log /root/.bbot /root/.config/bbot; \
    ls -la /opt/bbot-deps /opt/bbot-deps/tools

# Playwright MCP, CLI and playwright, installed from a committed lockfile
# (deploy/playwright-tools): npm ci checks every tarball against its lock
# integrity hash and runs no lifecycle scripts (none of these packages has an
# install script). The bins are linked into /usr/local/bin; the seeded browser
# MCP runs playwright-mcp directly, since `npx @playwright/mcp` queries the npm
# registry on every start. The ARGs must match package.json and the lock (checked
# here and in server/playwright_pins_test.go), and each pin must bundle Chromium
# 157.0.8103.50 or later (these bundle 159.0.8154.6, revision 1255); the test
# refuses older ones. Browsers come from the playwright-browsers stage; only their
# system libraries come from apt (`playwright install-deps`).
ARG PLAYWRIGHT_MCP_VERSION=0.0.86
ARG PLAYWRIGHT_CLI_VERSION=0.1.25
ARG PLAYWRIGHT_VERSION=1.65.1
# Agent processes run as the executor with HOME and XDG_CACHE_HOME in the data
# directory (server/execpriv_unix.go); the browsers stay in root's cache, which
# /root's 0711 lets the executor reach.
ENV PLAYWRIGHT_BROWSERS_PATH=/root/.cache/ms-playwright
COPY --from=playwright-browsers /out/ /root/.cache/ms-playwright/
COPY deploy/playwright-tools/package.json deploy/playwright-tools/package-lock.json /opt/playwright-tools/
RUN --mount=type=cache,target=/root/.npm set -eux; \
    cd /opt/playwright-tools; \
    npm ci --omit=dev --ignore-scripts --no-audit --no-fund; \
    check() { got="$(node -p "require('/opt/playwright-tools/node_modules/$1/package.json').version")"; \
      [ "$got" = "$2" ] || { echo "$1: lock installs $got, Dockerfile pins $2" >&2; exit 1; }; }; \
    check @playwright/mcp "$PLAYWRIGHT_MCP_VERSION"; \
    check @playwright/cli "$PLAYWRIGHT_CLI_VERSION"; \
    check playwright "$PLAYWRIGHT_VERSION"; \
    for bin in playwright-mcp playwright-cli playwright; do \
      ln -s "/opt/playwright-tools/node_modules/.bin/$bin" "/usr/local/bin/$bin"; \
    done; \
    playwright-mcp --help >/dev/null; \
    playwright-cli --help >/dev/null; \
    playwright install-deps chromium; \
    rm -rf /var/lib/apt/lists/*
# Offline: `install` is a no-op only when both playwright-core copies (playwright's
# and the one @playwright/mcp and @playwright/cli share) find the copied browsers,
# and fails if it would download. Then launch headless Chromium through each.
RUN --network=none set -eux; \
    cd /opt/playwright-tools; \
    node_modules/.bin/playwright install chromium; \
    node_modules/.bin/playwright-core install chromium; \
    for core in node_modules/playwright/node_modules/playwright-core node_modules/playwright-core; do \
      node -e "require('./$core').chromium.launch().then(b => b.close())"; \
    done
WORKDIR /app
# A passwd and group entry for the agent executor (the default -exec-uid and
# -exec-gid, 10001). Agent processes and stdio MCP servers run as that uid, and
# programs that look their own user up refuse to start without an entry: ssh
# exits with "No user exists for uid 10001". The home is the executor home the
# server prepares under the data directory. A custom -exec-uid needs its own entry.
RUN groupadd --gid 10001 artex-exec \
    && useradd --uid 10001 --gid 10001 --no-create-home --home-dir /app/data/exec-home \
       --shell /usr/sbin/nologin artex-exec
# Binary compiled from source in the build stage above.
COPY --from=build /out/artex /app/artex
# Daemon startup script: relaunches the process after a crash and forwards SIGTERM
# to artex — docker stop only signals PID 1; without forwarding, artex never receives it,
# cannot shut down gracefully, and is hard-killed by SIGKILL after 10 seconds.
COPY start.sh /app/start.sh
RUN chmod 0711 /app \
    && chmod +x /app/artex /app/start.sh \
    && mkdir -p -m 0700 /app/keys \
    && chmod 0711 /root
# No setuid or setgid programs (su, passwd, mount, ...): an
# agent process runs as the executor and must not regain root through one, even
# when the container runs without docker-compose.yml's no-new-privileges.
RUN find / -xdev -perm /6000 -type f -exec chmod a-s {} +
COPY skills/ /app/skills/
# Declared last: an ARG is part of the cache key of every RUN after it, and the
# revision changes on each commit, so declaring it earlier rebuilt the whole stage.
ARG ARTEX_VERSION=dev
ARG ARTEX_REVISION=
LABEL org.opencontainers.image.title="ARTEX" \
      org.opencontainers.image.version="${ARTEX_VERSION}" \
      org.opencontainers.image.revision="${ARTEX_REVISION}"
# persistence points: data/ (traffic index, task files, transcripts) and keys/ (jwt.key, secret.key, via ARTEX_JWT_KEY_DIR)
VOLUME ["/app/data", "/app/keys"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]
