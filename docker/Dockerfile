# NordVPN Transmission helper as a container image, for Docker hosts.
# Needs: --network host --pid host --cap-add NET_ADMIN --cap-add SYS_PTRACE --device /dev/net/tun
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY src/ .
ARG VERSION=dev
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /nordvpnd .

FROM alpine:3.20
ARG VERSION=dev
LABEL org.opencontainers.image.title="NordVPN Transmission" \
      org.opencontainers.image.description="Routes Transmission, and only Transmission, through NordVPN (NordLynx) with a kill switch." \
      org.opencontainers.image.source="https://github.com/dtheofilopoulos/nordvpn-transmission" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${VERSION}"
RUN apk add --no-cache iproute2 iptables ca-certificates
COPY --from=build /nordvpnd /usr/local/bin/nordvpnd
COPY docker/entrypoint.sh /entrypoint.sh
ENV NORDVPND_VARDIR=/config NORDVPND_ROOTDIR=/config/root
VOLUME /config
ENTRYPOINT ["/bin/sh", "/entrypoint.sh"]
