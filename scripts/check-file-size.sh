#!/usr/bin/env bash
# Source-file size ratchet. A new file may not pass MAX lines, and a file
# already over it may not grow past the size recorded in the baseline. Shrink a
# file and run with --update to lock the smaller size in.
#
#   scripts/check-file-size.sh            check
#   scripts/check-file-size.sh --update   rewrite the baseline from the tree
set -euo pipefail

MAX=600
cd "$(dirname "${BASH_SOURCE[0]}")/.."
BASELINE=.github/file-size-baseline.txt

sizes() {
  git ls-files -z 'app/*.go' 'app/*.ts' 'app/*.tsx' 'app/*.rs' \
    | grep -zvE '(_test\.go|\.test\.tsx?|\.spec\.ts|\.d\.ts)$|/(__tests__|tests|testdata|gen|messages|integration)/' \
    | xargs -0 wc -l \
    | awk -v max="$MAX" '$2 != "total" && $1 > max { print $1, $2 }' \
    | sort -k2
}

if [[ "${1:-}" == "--update" ]]; then
  sizes > "$BASELINE"
  echo "baseline: $(wc -l < "$BASELINE" | tr -d ' ') files over $MAX lines"
  exit 0
fi

fail=0
while read -r lines path; do
  allowed="$(awk -v p="$path" '$2 == p { print $1 }' "$BASELINE")"
  if [[ -z "$allowed" ]]; then
    echo "::error file=$path::$path has $lines lines; new files stay under $MAX. Split it by feature."
    fail=1
  elif (( lines > allowed )); then
    echo "::error file=$path::$path grew from $allowed to $lines lines. Move the new code to its own file."
    fail=1
  fi
done < <(sizes)

if (( fail == 0 )); then echo "file sizes ok"; fi
exit "$fail"
