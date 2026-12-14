#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 1 || -z "$1" ]]; then
  echo "Usage: bash scripts/check-staging.sh BASE_URL" >&2
  exit 2
fi

base_url=${1%/}
slug=taniarascia/mvc
github_id=199115298

fetch() {
  curl --fail --silent --show-error --max-time 120 "$@"
}

echo "Checking service health"
fetch "$base_url/healthz" | jq -e '.status == "ok"' >/dev/null

echo "Searching for $slug"
fetch --get --data-urlencode "q=repo:$slug" "$base_url/v1/repos/search" |
  jq -e --arg slug "$slug" --argjson id "$github_id" \
    'any(.items[]; .slug == $slug and .github_id == $id)' >/dev/null

echo "Opening the evidence preview"
fetch "$base_url/v1/repos/$slug/preview" |
  jq -e --arg slug "$slug" --argjson id "$github_id" \
    '.slug == $slug and .github_id == $id and (.sections | type == "array" and length > 0)' >/dev/null

echo "Staging served search and preview for $slug"
