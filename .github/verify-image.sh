#!/usr/bin/env bash
# Check the immutable registry digest before promoting a rolling tag.
set -euo pipefail
image=$1
[[ "$image" =~ @sha256:[a-f0-9]{64}$ ]]
docker buildx imagetools inspect "$image" --format '{{json .Image}}' |
  jq -e --arg rev "$GITHUB_SHA" --arg version "$VERSION" '
    all(.["linux/amd64"], .["linux/arm64"];
      .config.Labels["org.opencontainers.image.revision"] == $rev and
      .config.Labels["org.opencontainers.image.version"] == $version)' >/dev/null
# BuildKit uses different build type identifiers in SLSA v0.2 and v1.
docker buildx imagetools inspect "$image" --format '{{json .Provenance}}' |
  jq -e 'all(.["linux/amd64"], .["linux/arm64"];
    .SLSA | type == "object" and (
      .buildType == "https://mobyproject.org/buildkit@v1" or
      .buildDefinition.buildType == "https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md"
    ))' >/dev/null
