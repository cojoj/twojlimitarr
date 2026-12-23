#!/usr/bin/env bash
# Render the release body separately from the downloadable installation assets.
set -euo pipefail

# Each level-two heading starts a section. Promote its subheadings for GitHub.
notes=$(awk -v heading="## $VERSION" '
  /^##[[:space:]]/ {
    selected = ($0 == heading)
    if (selected) matches++
    next
  }
  selected {
    if (/^###/) sub(/^#/, "")
    print
  }
  END { if (matches != 1) exit 1 }
' CHANGELOG.md) || {
  echo "Expected exactly one '## $VERSION' heading in CHANGELOG.md." >&2
  exit 1
}
if [[ ! "$notes" =~ [^[:space:]] ]]; then
  echo "Add release highlights under '## $VERSION' in CHANGELOG.md." >&2
  exit 1
fi
if [[ ${1:-} != --preview && ! ${DIGEST:-} =~ ^sha256:[a-f0-9]{64}$ ]]; then
  echo "Invalid image digest." >&2
  exit 1
fi

repo="$GITHUB_SERVER_URL/$GH_REPO"
assets="$repo/releases/download/v$VERSION"
readme="$repo/blob/v$VERSION/README.md"

printf '%s\n' "${notes#$'\n'}"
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
