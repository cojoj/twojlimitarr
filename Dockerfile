FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -buildvcs=false -ldflags="-X fetchbay/internal/adapter.Version=$VERSION" -o /out/fetchbay ./cmd/fetchbay

FROM scratch
ARG VERSION=dev
ARG REVISION=unknown
ARG SOURCE
LABEL org.opencontainers.image.title="Fetchbay" \
      org.opencontainers.image.description="Self-hosted multihosting search and downloads with Newznab and SABnzbd integration" \
      org.opencontainers.image.version=$VERSION \
      org.opencontainers.image.revision=$REVISION \
      org.opencontainers.image.source=$SOURCE \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/fetchbay /usr/local/bin/fetchbay
COPY LICENSE THIRD_PARTY_NOTICES.md /usr/share/doc/fetchbay/
ENV LISTEN_ADDR=0.0.0.0:8486 STATE_PATH=/state/adapter-go.db DOWNLOAD_DIR=/downloads
USER 1000:1000
EXPOSE 8486
HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 CMD ["/usr/local/bin/fetchbay", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/fetchbay"]
