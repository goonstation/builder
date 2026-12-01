# syntax=docker/dockerfile:1

FROM golang:1.27-trixie AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/goonstation-builder ./cmd/goonstation-builder

# Debian trixie provides Python 3.13 (goonstation tooling needs 3.12+). Node is
# needed for the tgui/browserassets build; BYOND's DreamMaker is a
# 32-bit binary, so the i386 runtime libraries are installed alongside.
FROM node:24-trixie-slim

RUN dpkg --add-architecture i386 \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl git rsync tar gzip unzip libcap2-bin tini \
        python3 python3-venv python3-pip \
        libc6:i386 libgcc-s1:i386 libstdc++6:i386 zlib1g:i386 libssl3t64:i386 libcurl4t64:i386 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/goonstation-builder /usr/local/bin/goonstation-builder

# Two users: `builder` runs the service and holds the tokens and build
# secrets; `node` (uid 1000) runs every command that touches repo-controlled
# code. The service gets only the capabilities it needs to start, stop and
# manage the build user's processes and files, as file capabilities, so it
# does not run as root. These are all in Docker's default capability set; do
# not run the container with no-new-privileges.
RUN groupadd --system --gid 1001 builder \
    && useradd --system --uid 1001 --gid builder --home-dir /data/builder-home --no-create-home builder \
    && setcap cap_setuid,cap_setgid,cap_kill,cap_chown,cap_fowner,cap_dac_override+ep /usr/local/bin/goonstation-builder \
    && mkdir -p /data && chown builder:builder /data

USER builder

ENV BUILDER_DATA_DIR=/data \
    BUILDER_LISTEN_ADDR=:8080 \
    BUILDER_BUILD_UID=1000 \
    BUILDER_BUILD_GID=1000
VOLUME /data
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s \
    CMD curl -fsS http://127.0.0.1:8080/livez || exit 1

# tini runs as PID 1 and reaps orphaned processes (build commands that
# escape their process group, git's detached gc), which would otherwise pile
# up as zombies.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/goonstation-builder"]
