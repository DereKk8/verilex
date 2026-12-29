#!/usr/bin/env bash
# Check an Author prompts comment, then create or update the PR's one comment.
# Usage: post.sh <pr-number|pr-url> <comment-file>   (run from the repository root)
set -euo pipefail
usage='usage: post.sh <pr-number|pr-url> <comment-file>'
target=${1:?$usage}
file=${2:?$usage}
url='^https://github\.com/([^/]+/[^/]+)/pull/([0-9]+)([/?#].*)?$'
if [[ $target =~ $url ]]; then
  repo=${BASH_REMATCH[1]} pr=${BASH_REMATCH[2]}
  target="https://github.com/$repo/pull/$pr"
elif [[ $target =~ ^[0-9]+$ ]]; then
  repo='{owner}/{repo}' pr=$target
else
  echo "post.sh: not a PR number or a github.com PR URL: $target" >&2
  exit 2
fi
"$(dirname "$0")/check.sh" "$file"
# gh-axi writes its errors to stdout, so show the captured output when a call fails.
forge() {
  local out
  out=$(gh-axi "$@") || { printf '%s\n' "$out" >&2; return 1; }
  printf '%s\n' "$out"
}
ids=$(forge api --paginate "repos/$repo/issues/$pr/comments" \
  --jq '.[] | select(.body | startswith("## Author prompts")) | .id')
id=${ids%%$'\n'*}
if [ -n "$id" ]; then
  forge api -X PATCH "repos/$repo/issues/comments/$id" --raw-field "body=$(<"$file")" >/dev/null
  echo "updated author prompts comment $id on PR $pr"
else
  forge pr comment "$target" --body-file "$file"
fi
