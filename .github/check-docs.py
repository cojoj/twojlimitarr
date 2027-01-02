"""Check local links in the README and guides without fetching external sites."""

import re
from functools import cache
from pathlib import Path
from urllib.parse import unquote, urlsplit


@cache
def headings(path):
    titles = re.findall(r"^#{1,6} (.+)$", path.read_text(), re.MULTILINE)
    return {re.sub(r"[^\w -]", "", title.lower()).replace(" ", "-") for title in titles}


readme = Path("README.md")
errors = []
if "](compose.yaml)" not in readme.read_text():
    errors.append("README.md must link to the tested compose.yaml")

# The Compose pin is also the public release trigger.
pins = re.findall(r"^    image: ghcr.io/cojoj/twojlimitarr:(.+)$", Path("compose.yaml").read_text(), re.M)
versions = re.findall(r"^## (.+)$", Path("CHANGELOG.md").read_text(), re.M)
if len(pins) != 1 or pins != versions[:1] or versions.count(pins[0]) != 1:
    errors.append("The Compose pin must match a unique first release in CHANGELOG.md")

for page in [readme, Path("CONTRIBUTING.md"), Path("SECURITY.md"), *sorted(Path("docs").rglob("*.md"))]:
    for link in re.findall(r"\]\(([^)]+)\)", page.read_text()):
        url = urlsplit(link)
        if url.scheme or url.netloc:
            continue
        target = page.parent / unquote(url.path) if url.path else page
        if not target.is_file() or (url.fragment and unquote(url.fragment) not in headings(target)):
            errors.append(f"{page}: broken link to {link}")

# Release notes and the balance migration notice link directly to the README.
for anchor in ("usage", "updating-and-backups", "reconciling-the-balance"):
    if anchor not in headings(readme):
        errors.append(f"README.md: missing release link target #{anchor}")

if errors:
    raise SystemExit("\n".join(errors))
