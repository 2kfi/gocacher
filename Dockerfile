# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS gateway-build
WORKDIR /src
COPY OCI/go.mod OCI/go.sum ./OCI/
COPY gateway/go.mod gateway/go.sum ./gateway/
RUN cd gateway && go mod download
COPY OCI ./OCI
COPY gateway ./gateway
RUN cd gateway && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gocache ./cmd/gocache \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gocahcer ./cmd/gocahcer

FROM debian:trixie-slim AS runtime
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates supervisor tzdata util-linux wget \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --system --gid 10001 gocache \
    && useradd --system --uid 10001 --gid gocache --home-dir /var/lib/regproxy --no-create-home gocache \
    && mkdir -p /var/lib/regproxy /var/cache/gocache/pypi /var/cache/gocache/apt /var/cache/gocache/pacman /var/cache/gocache/gamecdn /exports /etc/gocache \
    && chown -R gocache:gocache /var/lib/regproxy /var/cache/gocache /exports

COPY --from=gateway-build /out/gocache /usr/local/bin/gocache
COPY --from=gateway-build /out/gocahcer /usr/local/bin/gocahcer
COPY OCI/regproxy.yaml /etc/gocache/oci.yaml
COPY gateway/docker/gocache.yaml /etc/gocache/gocache.yaml
COPY docker/supervisord.conf /etc/supervisor/conf.d/gocache.conf
COPY docker/entrypoint.sh /usr/local/sbin/gocache-entrypoint
COPY docker/healthcheck-native.sh /usr/local/sbin/gocache-healthcheck

RUN chmod 0755 /usr/local/sbin/gocache-entrypoint /usr/local/sbin/gocache-healthcheck

VOLUME ["/var/lib/regproxy", "/var/cache/gocache/pypi", "/var/cache/gocache/apt", "/var/cache/gocache/pacman", "/var/cache/gocache/gamecdn", "/exports"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 \
    CMD ["/usr/local/sbin/gocache-healthcheck"]

ENTRYPOINT ["/usr/local/sbin/gocache-entrypoint"]
