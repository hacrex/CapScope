# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS build
# modernc.org/sqlite is pure Go; no C compiler needed. ca-certificates for
# HTTPS outbound from the scratch image.
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION
RUN VERSION="${VERSION:-$(cat VERSION)}" \
    && case "$VERSION" in ""|*[!a-zA-Z0-9._-]*) exit 1 ;; esac \
    && CGO_ENABLED=0 go build -mod=readonly -trimpath -tags "sqlite_omit_load_extension fts5" \
    -ldflags="-s -w -X main.version=$VERSION" -o /out/capscope ./cmd/capscope
# Named volumes inherit the image directory owner on first use. Keep /tmp
# writable for SQLite and /data private to the production Compose user.
RUN mkdir -p /out/runtime/tmp /out/runtime/data \
    && touch /out/runtime/tmp/.keep /out/runtime/data/.keep \
    && chmod 1777 /out/runtime/tmp && chmod 0700 /out/runtime/data

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build --chown=65532:65532 /out/runtime/ /
COPY --from=build /out/capscope /capscope
ENV LISTEN=:8080 DB_PATH=/data/capscope.db
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s CMD ["/capscope", "healthcheck"]
ENTRYPOINT ["/capscope"]
