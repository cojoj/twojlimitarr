# Development

Use the Go toolchain in [go.mod](go.mod). Test with synthetic accounts, media and disposable state only. Include regression tests for behavior changes.

```sh
gofmt -l cmd internal
go test -race ./...
go vet ./...
go mod verify
python3 .github/check-docs.py
docker build --build-arg VERSION=dev -t fetchbay:dev .
```

For local builds set `image: fetchbay:dev` in [compose.yaml](compose.yaml) and skip pulling. Document settings in [configuration](docs/configuration.md), operator actions in [operations](docs/operations.md) and migrations in the [changelog](CHANGELOG.md).

For a new provider, follow the [connector guide](docs/connectors.md#adding-a-connector).

Update [dependency notices](THIRD_PARTY_NOTICES.md) with dependency changes. Keep `modernc.org/libc` at the [SQLite driver’s required version](https://pkg.go.dev/modernc.org/sqlite#hdr-Fragile_modernc_org_libc_dependency).

## Releases

Bump the image version in [compose.yaml](compose.yaml) and add a matching `## MAJOR.MINOR.PATCH` section with upgrade and rollback steps in the changelog. Merging the bump into `main` in the public upstream repository runs **Release** automatically. It checks the merge, builds both architectures, verifies the image and promotes it to `latest`. Ordinary merges leave releases alone.

For a rehearsal, run **Release** on the branch with `publish=false` and inspect the notes, assets and image. If publishing is interrupted, check the tag, versioned image and `latest` digest before retrying. Never overwrite a version. Manual publishing requires the default branch and matching repository and package visibility.

The private image workflow updates `main` on default-branch pushes. Private pulls require `read:packages`. Before public launch, review repository and package visibility separately, including history, artifacts, provenance, provider terms and branding.
