FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -buildvcs=false -ldflags="-X twojlimitarr/internal/adapter.Version=$VERSION" -o /out/twojlimitarr ./cmd/twojlimitarr

FROM scratch
ARG VERSION=dev
ARG REVISION=unknown
ARG SOURCE
LABEL org.opencontainers.image.title="TwojLimitarr" \
      org.opencontainers.image.description="TwojLimit connector for Newznab and SABnzbd clients" \
      org.opencontainers.image.version=$VERSION \
      org.opencontainers.image.revision=$REVISION \
      org.opencontainers.image.source=$SOURCE \
      org.opencontainers.image.licenses="MIT"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/twojlimitarr /usr/local/bin/twojlimitarr
COPY LICENSE THIRD_PARTY_NOTICES.md /usr/share/doc/twojlimitarr/
ENV LISTEN_ADDR=0.0.0.0:8486 STATE_PATH=/state/adapter-go.db DOWNLOAD_DIR=/downloads
USER 1000:1000
EXPOSE 8486
HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 CMD ["/usr/local/bin/twojlimitarr", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/twojlimitarr"]
