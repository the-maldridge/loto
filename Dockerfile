# syntax=docker/dockerfile:1

# The SQLite driver is cgo, so a static binary needs a C toolchain that
# can link statically. Alpine's musl does; glibc cannot. The result has
# no dynamic dependencies and runs FROM scratch.
ARG GO_VERSION=1.26
FROM golang:${GO_VERSION}-alpine AS build
RUN apk add --no-cache gcc musl-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# GOWORK=off: a developer's go.work must never leak into a release.
ENV CGO_ENABLED=1 GOWORK=off
RUN go build -trimpath \
    -ldflags '-s -w -linkmode external -extldflags "-static"' \
    -o /out/loto ./cmd/loto \
 && mkdir -p -m 1777 /out/root/data \
 && ! ldd /out/loto 2>/dev/null

# bin exports only the binary: docker build --target bin --output out .
FROM scratch AS bin
COPY --from=build /out/loto /loto

# The CA bundle is for outbound TLS: health checkers and LDAP. No USER
# is set, so whatever runs the container chooses the uid; /data is
# world-writable (sticky) so any uid can create the database there.
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
# Copying a directory's contents does not carry the directory's own mode,
# so /data is copied as an entry of a staging root to keep its 1777.
COPY --from=build /out/root/ /
COPY --from=build /out/loto /loto
ENV LOTO_DB=/data/loto.db
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/loto"]
CMD ["serve"]
