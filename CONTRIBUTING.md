# Development

Use the Go toolchain in [go.mod](go.mod). Test with synthetic accounts, media and disposable state only. Include regression tests for behavior changes.

```sh
gofmt -l cmd internal
go test -race ./...
go vet ./...
go mod verify
python3 .github/check-docs.py
docker build --build-arg VERSION=dev -t twojlimitarr:dev .
```

For local builds set `image: twojlimitarr:dev` in [compose.yaml](compose.yaml) and skip pulling. Document settings in [configuration](docs/configuration.md), operator actions in [operations](docs/operations.md) and migrations in the [changelog](CHANGELOG.md).

Update [dependency notices](THIRD_PARTY_NOTICES.md) with dependency changes. Keep `modernc.org/libc` at the [SQLite driver’s required version](https://pkg.go.dev/modernc.org/sqlite#hdr-Fragile_modernc_org_libc_dependency).

## Releases

1. Choose a new `MAJOR.MINOR.PATCH` above the latest release. Update the Compose image tag and [Release workflow](.github/workflows/release.yaml) default together. Add one `## MAJOR.MINOR.PATCH` changelog section with upgrade and rollback steps.
2. Run **Release** with `publish=false`. Review the notes, installation assets and image. Test an isolated install.
3. Publish from the default branch with `publish=true` and `audience` matching both repository and GHCR package visibility. Verify the release, versioned image and `latest` digest. If interrupted, inspect all three before proceeding. Never overwrite a version.

The private image workflow updates `main` on default-branch pushes. Private pulls require `read:packages`. Before public launch, review repository and package visibility separately, including history, artifacts, provenance, provider terms and branding.
