#!/usr/bin/env bash
# A static test probe can read its input but cannot read another file or write it.
set -euo pipefail
probe="$RUNNER_TEMP/probe"
cc -static -x c -o "$probe" - <<'C'
#include <stdio.h>
#include <errno.h>
int main(void) {
  FILE *input = fopen("/proc/self/fd/3", "r");
  if (!input || fgetc(input) != 'F') return 1;
  if (fopen("/etc/passwd", "r") || errno != EACCES) return 2;
  if (fopen("/proc/self/fd/3", "a") || errno != EACCES) return 3;
  return 0;
}
C
echo Fixture > "$RUNNER_TEMP/media"
"$1" --probe "$probe" -v error 3<"$RUNNER_TEMP/media"
