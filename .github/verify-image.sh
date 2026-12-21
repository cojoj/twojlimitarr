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
docker buildx imagetools inspect "$image" --format '{{json .Provenance}}' |
  jq -e 'all(.["linux/amd64"], .["linux/arm64"];
    .SLSA | type == "object" and ((.buildType // .buildDefinition.buildType) | startswith("https://mobyproject.org/buildkit@")))' >/dev/null
