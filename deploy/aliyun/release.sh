#!/usr/bin/env bash
# Release the personal Aliyun gateway. One command, no ceremony.
#   deploy/aliyun/release.sh            build, image, rehearse, switch, verify
#   deploy/aliyun/release.sh rehearse   build, then leave a rehearsal instance running on a copy of production data
#   deploy/aliyun/release.sh stop       remove that rehearsal instance
#   deploy/aliyun/release.sh rollback   back to the image from before the last switch
set -euo pipefail

host=${RELEASE_HOST:-aliyun}
here=$(cd "$(dirname "$0")" && pwd)
tools=/opt/gpt-load/bin/release
revision=$(git rev-parse HEAD)
version="2.0.0-fork-${revision:0:12}"
# The build worktree is removed on exit; the trap outlives the function that set it.
WORKTREE=
release=
tag=
trap '[[ -n "$WORKTREE" ]] && git worktree remove --force "$WORKTREE" >/dev/null 2>&1; true' EXIT

ssh_() { ssh -o BatchMode=yes -o ConnectTimeout=20 "$host" "$@"; }
scp_() { scp -q -o BatchMode=yes -o ConnectTimeout=20 "$@"; }

# Builds HEAD in a detached worktree, so nothing lying around uncommitted in
# the checkout can end up in the binary. Same steps as the Dockerfile's build stages.
build() { # OUT_DIR
  local log
  log=$(mktemp)
  WORKTREE=$(mktemp -d "${TMPDIR:-/tmp}/gpt-load-release.XXXXXX")
  rmdir "$WORKTREE"
  git worktree add --detach "$WORKTREE" "$revision" >/dev/null
  if ! (cd "$WORKTREE/web" && pnpm install --frozen-lockfile --reporter=silent && pnpm run build) > "$log" 2>&1; then
    cat "$log"
    exit 1
  fi
  if ! GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -C "$WORKTREE" -trimpath -buildvcs=false \
    -ldflags "-s -w -X gpt-load/internal/platform/version.Version=$version" \
    -o "$1/gpt-load-linux-amd64" . > "$log" 2>&1; then
    cat "$log"
    exit 1
  fi
  rm -f "$log"
}

upload_tools() {
  ssh_ "mkdir -p '$tools' && chmod 700 '$tools'"
  scp_ "$here/release/remote.sh" "$here/release/quota_rows.py" "$host:$tools/"
}

# Builds HEAD and uploads it as a new release directory on the server.
prepare() {
  local out
  out=$(mktemp -d "${TMPDIR:-/tmp}/gpt-load-release-out.XXXXXX")
  build "$out"
  release="/opt/gpt-load/releases/${revision}-$(date -u +%Y%m%dT%H%M%SZ)"
  tag="wonderyuan/gpt-load:sha-${revision}-${release##*-}"
  cat > "$out/delivery.json" <<EOF
{
  "revision": "$revision",
  "version": "$version",
  "binary_sha256": "$(shasum -a 256 "$out/gpt-load-linux-amd64" | awk '{print $1}')"
}
EOF
  upload_tools
  ssh_ "mkdir -p '$release' && chmod 700 '$release'"
  scp_ "$out/gpt-load-linux-amd64" "$out/delivery.json" "$host:$release/"
  rm -rf "$out"
  echo "built $version, uploaded to $release"
}

run() { ssh_ "bash '$tools/remote.sh' $*"; }

action=${1:-deploy}
started=$SECONDS
case "$action" in
  deploy)
    prepare
    run image "$release" "$tag"
    run rehearse "$release" "$tag"
    run switch "$release" "$tag"
    run verify
    ;;
  rehearse)
    prepare
    run image "$release" "$tag"
    run rehearse-keep "$release" "$tag"
    ;;
  stop | rollback)
    upload_tools
    run "$action"
    ;;
  *)
    sed -n 's/^#   //p' "$0" >&2
    exit 2
    ;;
esac
echo "release $action: done in $((SECONDS - started))s"
