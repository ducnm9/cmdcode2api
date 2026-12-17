FROM golang:1.25-alpine AS build
# Networks that cannot reach proxy.golang.org can override:
#   docker build --build-arg GOPROXY=https://goproxy.cn,direct .
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o /out/cmdcode2api ./cmd/cmdcode2api

# Optional kiro-cli for the experimental kiro/* backend (see README "Kiro").
# It is installed with the official installer, which verifies the package
# checksum. kiro-cli 3.x needs glibc >= 2.26, so this stage and the runtime
# image are Debian rather than Alpine (the gateway binary itself is static).
# Skip kiro-cli to keep the image small:
#   docker build --build-arg INSTALL_KIRO_CLI=false .
# KIRO_CLI_VERSION pins the release; empty means the latest stable.
FROM debian:bookworm-slim AS kiro
ARG INSTALL_KIRO_CLI=true
ARG KIRO_CLI_VERSION=3.11.0
RUN mkdir -p /out && if [ "$INSTALL_KIRO_CLI" = "true" ]; then \
      apt-get update && \
      apt-get install -y --no-install-recommends curl unzip ca-certificates && \
      curl -fsSL https://cli.kiro.dev/install -o /tmp/kiro-install.sh && \
      Q_INSTALL_GLOBAL=1 bash /tmp/kiro-install.sh --force --no-modify-path \
        ${KIRO_CLI_VERSION:+--version "$KIRO_CLI_VERSION"} && \
      cp /usr/local/bin/kiro-cli* /out/ ; \
    fi

FROM debian:bookworm-slim
RUN apt-get update && \
    apt-get install -y --no-install-recommends ca-certificates tzdata && \
    rm -rf /var/lib/apt/lists/*
COPY --from=build /out/cmdcode2api /usr/local/bin/cmdcode2api
COPY --from=kiro /out/ /usr/local/bin/

# config.yaml and usage.json live in /data — mount a volume there so both
# survive container replacement.
WORKDIR /data
VOLUME /data
# kiro-cli unpacks a ~420 MB runtime into its HOME on first launch. Keeping
# that HOME on the /data volume means a redeploy does not pay for it again.
ENV KIRO_HOME_DIR=/data/kiro-home
EXPOSE 11434

# --host 0.0.0.0 makes the gateway reachable from outside the container;
# flags override config.yaml, so no config edit is needed.
ENTRYPOINT ["cmdcode2api"]
CMD ["--host", "0.0.0.0"]
