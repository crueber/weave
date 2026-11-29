#!/bin/sh
# Prints the current multi-arch digest of every pinned base image, ready to paste into
# Dockerfile, runner/docker-compose.yml and .forgejo/workflows/ci.yml (see docs/MAINTENANCE.md).
#
#   scripts/update-pins.sh            # print "tag@digest" lines
#   scripts/update-pins.sh --check    # exit 1 if any pin in the repo differs from the registry
#
# Needs one of: docker (buildx imagetools), crane, skopeo+jq. It only reads registry metadata;
# nothing is pulled or run.
set -eu
cd "$(dirname "$0")/.."

# Keep this list in sync with the pins in the files named above.
IMAGES="golang:1.27
gcr.io/distroless/static-debian13:nonroot
quay.io/buildah/stable:latest
code.forgejo.org/forgejo/runner:6
node:20-bookworm"

# GitHub Actions used in scripts/publish/*.yml (pinned by full 40-char commit SHA).
GH_ACTIONS="actions/checkout@v4
actions/checkout@v7
actions/setup-go@v5
softprops/action-gh-release@v2
docker/metadata-action@v5
docker/login-action@v3
docker/build-push-action@v6
actions/configure-pages@v6
actions/upload-pages-artifact@v5
actions/deploy-pages@v5"

gh_sha() {
  spec="$1"
  repo="${spec%@*}"
  tag="${spec#*@}"
  out=$(git ls-remote "https://github.com/${repo}.git" "refs/tags/${tag}" "refs/tags/${tag}^{}" 2>/dev/null || true)
  sha=$(printf '%s\n' "$out" | awk '/\^\{\}$/{print $1; exit}')
  if [ -z "$sha" ]; then
    sha=$(printf '%s\n' "$out" | awk 'NR==1{print $1}')
  fi
  printf '%s' "$sha"
}

digest() {
  ref="$1"
  if command -v crane >/dev/null 2>&1; then
    crane digest "$ref"
  elif command -v docker >/dev/null 2>&1 && docker buildx version >/dev/null 2>&1; then
    docker buildx imagetools inspect "$ref" --format '{{json .Manifest.Digest}}' | tr -d '"'
  elif command -v skopeo >/dev/null 2>&1 && command -v jq >/dev/null 2>&1; then
    skopeo inspect --raw "docker://$ref" | sha256sum | sed 's/^/sha256:/; s/ .*//'
  else
    echo "update-pins: need crane, docker buildx, or skopeo+jq" >&2
    exit 2
  fi
}

check=0
[ "${1:-}" = "--check" ] && check=1
stale=0
for ref in $IMAGES; do
  d=$(digest "$ref")
  [ -n "$d" ] || { echo "update-pins: no digest for $ref" >&2; exit 1; }
  if [ "$check" = 1 ]; then
    if grep -rqF "$ref@$d" Dockerfile runner/docker-compose.yml .forgejo/workflows/ci.yml; then
      echo "ok     $ref@$d"
    else
      echo "STALE  $ref -> $d"
      stale=1
    fi
  else
    echo "$ref@$d"
  fi
done
# Verify every `uses:` in scripts/publish/*.yml and .forgejo/workflows/*.yml is pinned to a 40-char commit SHA and up to date.
if [ "$check" = 1 ]; then
  if grep -rnE 'uses:\s+[A-Za-z0-9._-]+/[A-Za-z0-9._-]+@' scripts/publish/*.yml .forgejo/workflows/*.yml | grep -qvE '@[0-9a-f]{40}(\s|#|$)'; then
    echo "UNPINNED GitHub Action reference in workflow files:" >&2
    grep -rnE 'uses:\s+[A-Za-z0-9._-]+/[A-Za-z0-9._-]+@' scripts/publish/*.yml .forgejo/workflows/*.yml | grep -vE '@[0-9a-f]{40}(\s|#|$)' >&2
    stale=1
  fi
fi
for spec in $GH_ACTIONS; do
  repo="${spec%@*}"
  tag="${spec#*@}"
  sha=$(gh_sha "$spec")
  if [ -z "$sha" ]; then
    echo "update-pins: could not resolve $spec" >&2
    stale=1
    continue
  fi
  if [ "$check" = 1 ]; then
    if grep -rqF "${repo}@${sha}" scripts/publish/*.yml .forgejo/workflows/*.yml; then
      echo "ok     ${repo}@${sha} # ${tag}"
    else
      echo "STALE  ${spec} -> ${repo}@${sha}"
      stale=1
    fi
  else
    echo "${repo}@${sha} # ${tag}"
  fi
done
exit "$stale"
