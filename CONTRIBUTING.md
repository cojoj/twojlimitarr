# Development

Use Go 1.26+ and the checked-in module files. The preferred toolchain in `go.mod` and the Docker builder both use Go 1.27.5. Tests use synthetic credentials, responses, and media. Never connect automated tests to real accounts or existing state.

```sh
go test -race ./...
go vet ./...
go mod verify
docker build --build-arg VERSION=dev -t twojlimitarr:dev .
```

To try that image, set `image: twojlimitarr:dev` in `compose.yaml`; skip `docker compose pull` for local builds. CI checks formatting, race tests, vet, modules, Go vulnerabilities, secrets, runtime image vulnerabilities, Linux probe isolation, Linux AMD64/ARM64 builds, that the Compose block in the README is `compose.yaml`, and an isolated start of that file with authentication, restart/restore, and networking. `ffprobe` is not needed for tests. Source changes should include behavior-focused tests where appropriate.

Dependabot checks Go modules, the Docker builder and GitHub Actions weekly. When updating dependencies, refresh the versions and license texts in `THIRD_PARTY_NOTICES.md`. Keep `modernc.org/libc` at the exact version required by [the SQLite driver](https://pkg.go.dev/modernc.org/sqlite#hdr-Fragile_modernc_org_libc_dependency). Dependabot skips independent updates to that module.

## Private images

While the repository is private, the **Private image** workflow publishes only from the default branch. Other branches run the normal checks without publishing an image. After the checks pass it pushes `ghcr.io/<owner>/<repository>:sha-<commit>` for Linux AMD64/ARM64 and reports the digest in the run summary. On a push to the default branch it then moves the rolling image tag `main` to that tested digest without rebuilding; a run whose commit has been superseded on the branch skips that step. It creates no Git tag, release, or `latest` image tag. The workflow pushes only when the repository is private, the package is absent or private, and the registry refuses anonymous access to it; it checks the package again after the push. Pulling needs a token with `read:packages`. Package visibility is separate from repository visibility. Before making the package public, review its existing image versions and provenance and remove any internal history that should not become public.

## Releases

Run **Release** manually. Use a new `MAJOR.MINOR.PATCH` version. Update the example version in the README, Compose file and workflow default together.

Add a section at the top of the [changelog](CHANGELOG.md) with the exact heading `## MAJOR.MINOR.PATCH` (for example, `## 0.8.0`). Use `###` for feature headings. Describe what changed for users and any required settings, migrations or rollback steps. The workflow takes everything up to the next `##` heading and adds a comparison with the previous stable release, versioned installation links, the image and its verified digest.

Test a dry run first and review the highlights and installation links in the **prepare** job summary. The links resolve once the release exists. Dry runs warn if the version is missing. Publishing requires exactly one nonempty section for that version before the build starts.

With `publish=false` (the default), the workflow uses read-only repository permissions, reruns checks, builds Linux AMD64/ARM64 images and uploads the OCI image and installation assets only. It creates no Git tag, release or registry image. The generated `compose.yaml` pins the selected version. Admin-authenticated `/health` and `--version` report that version.

To publish, dispatch from the default branch with `publish=true`. Set `audience` to the existing visibility of both the repository and GHCR package. It defaults to `private`. Mismatches stop publication. The workflow never changes visibility. A public repository with a private package can still run checks and dry runs.

The workflow checks visibility and anonymous registry access before pushing, before creating the release and after promotion. It refuses existing tags or images (`cmd/releasecheck`) and versions older than or equal to any published normal release. Only the publishing job receives write permissions. It copies the prepared OCI archive with digest preservation, checks version and revision labels and BuildKit provenance for both platforms, tests the pushed image by digest with synthetic credentials, creates a GitHub release and promotes the same digest to `latest`.

Versioned tags are never overwritten by the workflow. Only the private image workflow updates `main`. Ordinary pushes never move `latest`. Use an explicit version for controlled upgrades or `latest` with your container manager's updater. A moving tag does not restart an existing container by itself. Keep an application-consistent state backup and the previous image version for rollback.

If publication stops after pushing an image, creating a release or moving `latest`, inspect the workflow summary, registry digest and release before proceeding. Publication across GitHub and GHCR is not atomic. Do not rerun blindly or overwrite a version: finish promotion of the verified digest if the release already exists, or choose a new version. A queued release cancelled by GitHub concurrency has not necessarily run; inspect its status.

## Public launch checklist

- Review the tracked tree, Actions logs and artifacts, release assets, image provenance and Git history (including old commits linked from workflow runs) for credentials, personal infrastructure and unwanted metadata. Existing release tags retain old history; any planned history cleanup must also account for those tags and images.
- Confirm acceptable provider API use and branding. This project is independent; an account or official integration does not establish permission to redistribute a third-party integration.
- Review dependency notices and image contents. The code is MIT; the image holds the static binary, notices and a CA certificate bundle. It does not include FFmpeg.
- Complete a fresh installation using a release image and generated `compose.yaml`. Synthetic tests do not prove real-provider transfers or library imports.
- Review repository and package visibility separately. Check anonymous access to the intended release after publication. Never include a real account or state directory in a reproducer.
