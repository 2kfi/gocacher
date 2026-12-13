# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS gateway-build
WORKDIR /src
COPY OCI/go.mod OCI/go.sum ./OCI/
COPY gateway/go.mod gateway/go.sum ./gateway/
RUN cd gateway && go mod download
COPY OCI ./OCI
COPY gateway ./gateway
RUN cd gateway && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gocache ./cmd/gocache

# Pacoloco uses go-sqlite3, so its existing build remains separate from the
# CGO-disabled Go gateway. The native PyPI mirror is part of gocache itself.
FROM golang:1.27-bookworm AS pacoloco-build
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src/pacoloco
COPY deps/pacoloco/ ./
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/pacoloco .

FROM debian:trixie-slim AS runtime
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates supervisor tzdata util-linux wget \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --system --gid 10001 gocache \
    && useradd --system --uid 10001 --gid gocache --home-dir /var/lib/regproxy --no-create-home gocache \
    && mkdir -p /var/lib/regproxy /var/cache/gocache/pypi /var/cache/gocache/apt /var/cache/pacoloco /exports /etc/gocache \
    && chown -R gocache:gocache /var/lib/regproxy /var/cache/gocache /var/cache/pacoloco /exports \


COPY --from=gateway-build /out/gocache /usr/local/bin/gocache
COPY --from=pacoloco-build /out/pacoloco /usr/local/bin/pacoloco
COPY OCI/regproxy.yaml /etc/gocache/oci.yaml
COPY gateway/docker/gocache.yaml /etc/gocache/gocache.yaml
COPY docker/pacoloco.yaml /etc/pacoloco.yaml
COPY docker/supervisord.conf /etc/supervisor/conf.d/gocache.conf
COPY docker/entrypoint.sh /usr/local/sbin/gocache-entrypoint
COPY docker/healthcheck.sh /usr/local/sbin/gocache-healthcheck

RUN chmod 0755 /usr/local/sbin/gocache-entrypoint /usr/local/sbin/gocache-healthcheck

VOLUME ["/var/lib/regproxy", "/var/cache/gocache/pypi", "/var/cache/gocache/apt", "/var/cache/pacoloco", "/exports"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD ["/usr/local/sbin/gocache-healthcheck"]

ENTRYPOINT ["/usr/local/sbin/gocache-entrypoint"]
