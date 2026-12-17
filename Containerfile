# syntax=docker/dockerfile:1

# Dev environment for Torsher. Not used by the published image: this only
# carries the toolchains and native libraries needed to run the checks and a
# local engine build inside a rootless Podman container.
#
#   podman build -t torsher-dev .
#   podman run --rm --userns=keep-id --group-add keep-groups \
#     -v /srv/projects/torsher:/workspace -w /workspace \
#     -v /srv/projects/.cache/torsher/cache:/cache \
#     --memory=4g --cpus=2 torsher-dev bash

ARG NODE_VERSION=24.21.0
ARG GO_VERSION=1.24.4
ARG LIBTORRENT_VERSION=2.0.16

# libtorrent-rasterbar is linked statically into the torrent engine.
FROM node:${NODE_VERSION}-trixie-slim AS libtorrent
ARG LIBTORRENT_VERSION
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential ca-certificates curl pkg-config cmake \
      libboost-dev libboost-system-dev libssl-dev zlib1g-dev \
 && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL "https://github.com/arvidn/libtorrent/releases/download/v${LIBTORRENT_VERSION}/libtorrent-rasterbar-${LIBTORRENT_VERSION}.tar.gz" \
      -o /tmp/libtorrent.tar.gz \
 && mkdir -p /src/libtorrent \
 && tar -xzf /tmp/libtorrent.tar.gz -C /src/libtorrent --strip-components=1 \
 && cd /src/libtorrent \
 && cmake -S . -B build -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX=/usr/local \
      -DBUILD_SHARED_LIBS=OFF -Ddeprecated-functions=ON \
      -Dpython-bindings=OFF -Dbuild_tests=OFF -Dbuild_examples=OFF -Dbuild_tools=OFF \
 && cmake --build build -j"$(nproc)" \
 && cmake --install build \
 && rm -rf /src/libtorrent /tmp/libtorrent.tar.gz

FROM node:${NODE_VERSION}-trixie-slim

ARG GO_VERSION
ARG TARGETARCH
ENV DEBIAN_FRONTEND=noninteractive \
    SKIP_INSTALL_SIMPLE_GIT_HOOKS=1 \
    GOPATH=/cache/go \
    GOMODCACHE=/cache/go/pkg/mod \
    GOCACHE=/cache/go/build-cache \
    npm_config_store_dir=/cache/pnpm-store \
    XDG_CONFIG_HOME=/cache/config \
    XDG_CACHE_HOME=/cache/cache \
    XDG_DATA_HOME=/cache/data \
    PATH=/usr/local/go/bin:/cache/go/bin:$PATH

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential ca-certificates curl git pkg-config ffmpeg \
      libboost-dev libboost-system-dev libssl-dev libzstd-dev zlib1g-dev \
 && rm -rf /var/lib/apt/lists/*

# Static libtorrent archive and public headers produced in the stage above.
COPY --from=libtorrent /usr/local/include /usr/local/include
COPY --from=libtorrent /usr/local/lib /usr/local/lib

# Go 1.24 for the neutral engine and the cgo Rasterbar worker.
RUN curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${TARGETARCH}.tar.gz" \
      | tar -xz -C /usr/local \
 && ln -sf /usr/local/go/bin/go /usr/local/bin/go \
 && ln -sf /usr/local/go/bin/gofmt /usr/local/bin/gofmt

RUN npm install -g pnpm@12.14.0

WORKDIR /workspace
