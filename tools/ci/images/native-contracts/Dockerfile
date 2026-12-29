# syntax=docker/dockerfile:1
# The Native app contracts job's environment (ci.yml): Ubuntu 24.04 with the WebKitGTK libraries the
# Tauri app compiles against. The job installs Rust with rustup, from rust-toolchain.toml.
FROM ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09

ARG DEBIAN_FRONTEND=noninteractive

# A CI image is pinned by its digest where it is used, and rebuilding it brings its packages'
# security updates, so its apt packages stay unpinned.
# hadolint ignore=DL3008
RUN apt-get update \
    && apt-get install --yes --no-install-recommends \
        ca-certificates \
        curl \
        git \
        libappindicator3-dev \
        librsvg2-dev \
        libwebkit2gtk-4.1-dev \
        pkg-config \
        unzip \
        xz-utils \
    && rm -rf /var/lib/apt/lists/*
