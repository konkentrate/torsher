# Dev/build image for the libtorrent-rasterbar torrent engine.
# Not used by the production image; the production stage reuses the same
# libtorrent build recipe with --platform=$TARGETPLATFORM.
ARG GO_VERSION=1.24
FROM golang:${GO_VERSION}-bookworm

ARG LIBTORRENT_VERSION=2.0.16
ENV DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential ca-certificates curl pkg-config cmake \
      libboost-dev libboost-system-dev libssl-dev libzstd-dev zlib1g-dev \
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
 && ldconfig \
 && rm -rf /src/libtorrent /tmp/libtorrent.tar.gz

ENV CGO_ENABLED=1
WORKDIR /src
