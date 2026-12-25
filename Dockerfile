# syntax=docker/dockerfile:1
# Base images are pinned by digest (multi-arch index); Dependabot keeps them current.
# The Go stage always runs on the build host and cross-compiles for the target platform
# (fast multi-arch builds without QEMU emulation of the compiler).
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/blobfish ./cmd/blobfish

# Extract only the NFS client helper: the nfs-utils package pulls in python3, rpcbind and
# server daemons which are neither needed nor wanted in the runtime image.
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS nfs
RUN apk add --no-cache nfs-utils

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata libtirpc libmount libblkid krb5-libs keyutils-libs libcom_err libeconf \
 && addgroup -S -g 10001 blobfish && adduser -S -D -H -u 10001 -G blobfish blobfish \
 && mkdir -p /data /repos /mnt/blobfish /run/blobfish /keys && chmod 700 /keys \
 && chown 10001:10001 /data /repos
# mount.nfs without the setuid bit: it is only ever executed by the root mount helper.
COPY --from=nfs --chmod=0755 /sbin/mount.nfs /sbin/mount.nfs
RUN ln -s mount.nfs /sbin/mount.nfs4 && /sbin/mount.nfs -V
COPY --from=build /out/blobfish /usr/local/bin/blobfish
ENV BLOBFISH_DATA_DIR=/data BLOBFISH_LISTEN=:8443
VOLUME ["/data", "/keys"]
EXPOSE 8443
HEALTHCHECK --interval=30s --timeout=6s --start-period=20s CMD ["/usr/local/bin/blobfish", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/blobfish"]
CMD ["start"]
