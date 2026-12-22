# Tests and builds one plugin, with the framework it uses, in a pinned Go
# toolchain. Build deployments with the same image. The cache mounts keep Go's
# module and build caches in the Docker daemon between builds, so a warm
# daemon only recompiles what changed.
#
# googlehome and matrix also build a Rust static library, so the image adds
# the pinned Rust toolchain and cmake (matrix builds libopus from source).
FROM rust:1.99.0-bookworm@sha256:114c7a4425406451c2866b6aafe69fe29b1b298832db1277d411ac73c82d04d6 AS rust

FROM golang:1.26.10-bookworm@sha256:e0c50aecba3a2edfab18924d493cd9210b73c4746fc5fd5b3bb46e0ec7f0465a
ARG PLUGIN
WORKDIR /src
ENV GOMAXPROCS=2 \
    RUSTUP_HOME=/usr/local/rustup \
    CARGO_HOME=/usr/local/cargo \
    PATH=/usr/local/cargo/bin:$PATH
COPY --from=rust /usr/local/rustup /usr/local/rustup
COPY --from=rust /usr/local/cargo /usr/local/cargo
RUN apt-get update \
    && apt-get install -y --no-install-recommends cmake \
    && rm -rf /var/lib/apt/lists/* \
    && rustup component add rustfmt clippy
COPY go.mod go.sum ./
RUN --mount=type=cache,id=cliproxyapi-plugins-gomod,target=/go/pkg/mod \
    go mod download
COPY . ./
RUN --mount=type=cache,id=cliproxyapi-plugins-gomod,target=/go/pkg/mod \
    --mount=type=cache,id=cliproxyapi-plugins-gobuild,target=/root/.cache/go-build \
    --mount=type=cache,id=cliproxyapi-plugins-cargo-registry,target=/usr/local/cargo/registry \
    --mount=type=cache,id=cliproxyapi-plugins-cargo-git,target=/usr/local/cargo/git \
    make -C "${PLUGIN}" test build
