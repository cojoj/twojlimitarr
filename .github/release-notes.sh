#!/usr/bin/env bash
# Render the release body separately from the downloadable installation assets.
set -euo pipefail

notes=".github/releases/$VERSION.md"
if [[ ! -f "$notes" ]] || ! grep -q '[^[:space:]]' "$notes"; then
  echo "Add release highlights to $notes." >&2
  exit 1
fi
if [[ ${1:-} != --preview && ! ${DIGEST:-} =~ ^sha256:[a-f0-9]{64}$ ]]; then
  echo "Invalid image digest." >&2
  exit 1
fi

repo="$GITHUB_SERVER_URL/$GH_REPO"
assets="$repo/releases/download/v$VERSION"
readme="$repo/blob/v$VERSION/README.md"

cat "$notes"
if [[ -n ${PREVIOUS_TAG:-} ]]; then
  printf '\n[Full changelog](%s/compare/%s...v%s)\n' "$repo" "$PREVIOUS_TAG" "$VERSION"
fi

cat <<EOF

## Installation

[Download compose.yaml]($assets/compose.yaml) · [SHA256SUMS]($assets/SHA256SUMS) · [Setup guide]($readme#usage) · [Updating and backups]($readme#updating-and-backups)

**Linux AMD64 and ARM64** · \`$IMAGE\`
EOF
if [[ ${1:-} != --preview ]]; then
  printf '\n<details>\n<summary>Image digest</summary>\n\n`%s`\n\n</details>\n' "$DIGEST"
fi
