#!/usr/bin/env bash
# Server side of deploy/aliyun/release.sh. The local script uploads this file
# together with quota_rows.py and runs it over SSH.
# Usage: remote.sh ACTION [RELEASE_DIR [IMAGE_TAG]]
#   image         derive the candidate from the runtime image plus the uploaded binary
#   rehearse      start the candidate on a copy of production data, restart it, clean up
#   rehearse-keep same, but leave it running for manual checks ("stop" removes it)
#   stop          remove the rehearsal instance and its copy of the data
#   switch        stop production, back it up, point compose at the candidate; roll back if it does not come up
#   verify        read-only checks of the running service
#   rollback      back to the image from before the last switch
set -euo pipefail

ACTION=${1:?action}
RELEASE=${2:-}
TAG=${3:-}
CONTAINER=gpt-load-private-gpt-load-1
REHEARSAL=gpt-load-rehearsal
COMPOSE=(docker compose --project-directory /opt/gpt-load --file /opt/gpt-load/compose.yaml)
TOOLS="$(cd "$(dirname "$0")" && pwd)"

log() { printf '%s %s\n' "$(date +%T)" "$*"; }

# The in-container probe is the readiness signal; docker's own healthcheck only
# runs every 30s.
wait_ready() { # CONTAINER SECONDS
  local deadline=$((SECONDS + $2))
  while ((SECONDS < deadline)); do
    [[ "$(docker inspect "$1" --format '{{.State.Status}}')" == running ]] || return 1
    docker exec "$1" wget -q --spider -T 3 http://127.0.0.1:3001/health >/dev/null 2>&1 && return 0
    sleep 2
  done
  return 1
}

# Calls the management API from inside the container, so AUTH_KEY never leaves it.
api() { # CONTAINER METHOD PATH [BODY]
  if [[ $# -ge 4 ]]; then
    docker exec "$1" sh -c \
      'wget -q -O - --header "Authorization: Bearer $AUTH_KEY" --header "Content-Type: application/json" --post-data "$1" "http://127.0.0.1:3001$2"' \
      _ "$4" "$3"
  else
    docker exec "$1" sh -c \
      'wget -q -O - --header "Authorization: Bearer $AUTH_KEY" "http://127.0.0.1:3001$1"' _ "$3"
  fi
}

# Brings production up with the image named in an .env file and waits for it.
activate_env() { # ENV_FILE
  cp -a "$1" /opt/gpt-load/.env
  "${COMPOSE[@]}" up -d --no-deps gpt-load 2>&1 | tail -2
  wait_ready "$CONTAINER" 150
}

# A rehearsal copy of the data directory holds credentials: it never outlives
# the run that made it.
remove_rehearsal() {
  docker rm -f "$REHEARSAL" >/dev/null 2>&1 || true
  rm -rf /opt/gpt-load/releases/*/rehearsal
  return 0
}

# Nothing here opens the live database with SQLite. An outside reader has
# crashed the running writer with SIGBUS more than once (2026-10-27, 10-28,
# 12-20), each time while production was writing. A paused process cannot be
# mid-write, so the database and its WAL, copied as plain files, are a complete
# snapshot; SQLite rebuilds the rest when the copy is first opened.
snapshot() { # DEST_DIR
  local paused=
  trap '[[ -z "$paused" ]] || docker unpause "$CONTAINER" >/dev/null 2>&1; remove_rehearsal' EXIT
  # Unpauses production even if this script is killed outright.
  setsid sh -c 'sleep 60; docker unpause "$1" >/dev/null 2>&1 || true' _ "$CONTAINER" </dev/null >/dev/null 2>&1 &
  docker pause "$CONTAINER" >/dev/null
  paused=1
  cp /opt/gpt-load/data/gpt-load.db "$1/gpt-load.db"
  [[ ! -e /opt/gpt-load/data/gpt-load.db-wal ]] || cp /opt/gpt-load/data/gpt-load.db-wal "$1/gpt-load.db-wal"
  docker unpause "$CONTAINER" >/dev/null
  paused=
  trap remove_rehearsal EXIT
}

image() {
  local running base binary
  running=$(docker inspect "$CONTAINER" --format '{{.Image}}')
  # Candidates are built on one fixed runtime image. Building on the running
  # candidate instead would stack a 180 MB binary layer per release. The runtime
  # is the running image whenever that is not a candidate built here.
  base=gpt-load-runtime:base
  if [[ -z "$(docker image inspect "$running" --format '{{index .Config.Labels "io.gpt-load.binary.sha256"}}')" ]] \
    || ! docker image inspect "$base" >/dev/null 2>&1; then
    docker tag "$running" "$base"
  fi
  rm -rf "$RELEASE/context"
  mkdir -p "$RELEASE/context"
  printf 'FROM %s\nWORKDIR /app\nCOPY --chmod=0755 gpt-load-linux-amd64 /app/gpt-load\n' "$base" > "$RELEASE/Dockerfile"
  cp "$RELEASE/Dockerfile" "$RELEASE/context/Dockerfile"
  # The upload lives in the build context and leaves with it: the image is the copy we keep.
  mv "$RELEASE/gpt-load-linux-amd64" "$RELEASE/context/"
  mapfile -t labels < <(python3 -I -c '
import json, sys
d = json.load(open(sys.argv[1]))
for key, value in (
    ("org.opencontainers.image.revision", d["revision"]),
    ("org.opencontainers.image.source", "https://github.com/wonderyuan/gpt-load"),
    ("org.opencontainers.image.version", d["version"]),
    ("io.gpt-load.binary.sha256", d["binary_sha256"]),
):
    print("--label")
    print(f"{key}={value}")
' "$RELEASE/delivery.json")
  (cd "$RELEASE/context" && DOCKER_BUILDKIT=1 docker build -q --platform linux/amd64 "${labels[@]}" -t "$TAG" .)
  rm -rf "$RELEASE/context"
  binary=$(docker run --rm --entrypoint /bin/sh "$TAG" -c 'sha256sum /app/gpt-load' | cut -d' ' -f1)
  [[ "$binary" == "$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["binary_sha256"])' "$RELEASE/delivery.json")" ]] || {
    echo "the binary in the image is not the uploaded one"
    exit 1
  }
  python3 -I - "$RELEASE/delivery.json" "$TAG" <<'PY'
import json, subprocess, sys
path, tag = sys.argv[1:]
delivery = json.load(open(path))
image = json.loads(subprocess.check_output(["docker", "image", "inspect", tag]))[0]
digests = [d for d in image.get("RepoDigests") or [] if d.startswith("wonderyuan/gpt-load@sha256:")]
if not digests:
    sys.exit("candidate has no wonderyuan/gpt-load repo digest to pin")
delivery.update(tag=tag, image_id=image["Id"], immutable_image=digests[0])
json.dump(delivery, open(path, "w"), indent=2)
print("image " + digests[0])
PY
  docker run --rm --entrypoint /app/gpt-load "$TAG" version
}

rehearse() { # KEEP(0|1)
  local keep=$1
  remove_rehearsal
  trap remove_rehearsal EXIT
  mkdir -p "$RELEASE/rehearsal/data"
  chmod 700 "$RELEASE/rehearsal"
  cp -a /opt/gpt-load/data/auth.key /opt/gpt-load/data/encryption.key \
    /opt/gpt-load/data/models.dev.catalog.json /opt/gpt-load/data/fork-quota-reset-monitor.json "$RELEASE/rehearsal/data/"
  log "pausing production for a few seconds to copy its data"
  snapshot "$RELEASE/rehearsal/data"
  log "production resumed"
  chown -R 10001:10001 "$RELEASE/rehearsal/data"
  chmod 700 "$RELEASE/rehearsal/data"
  chmod 600 "$RELEASE/rehearsal/data"/*
  docker inspect "$CONTAINER" --format '{{range .Config.Env}}{{println .}}{{end}}' | grep -v '^PATH=' > "$RELEASE/rehearsal/env"
  chmod 600 "$RELEASE/rehearsal/env"
  docker run -d --name "$REHEARSAL" --network none --user 10001:10001 \
    --memory 384m --memory-swap 384m --cpus 1 --pids-limit 128 \
    --cap-drop ALL \
    --env-file "$RELEASE/rehearsal/env" --volume "$RELEASE/rehearsal/data:/app/data" "$TAG" >/dev/null
  wait_ready "$REHEARSAL" 150 || { docker logs --tail 40 "$REHEARSAL" 2>&1 | tail -40; exit 1; }
  log "candidate $(docker exec "$REHEARSAL" /app/gpt-load version) started on a copy of production data"
  if ((keep)); then
    trap - EXIT
    cat <<USAGE
Rehearsal instance is up, without network, on a copy of production data.
  call its API:  ssh aliyun docker exec $REHEARSAL sh -c 'wget -q -O - --header "Authorization: Bearer \$AUTH_KEY" http://127.0.0.1:3001/api/access-keys'
  restart it:    ssh aliyun docker restart $REHEARSAL
  remove it:     deploy/aliyun/release.sh stop
USAGE
    return
  fi
  docker stop -t 20 "$REHEARSAL" >/dev/null
  docker start "$REHEARSAL" >/dev/null
  wait_ready "$REHEARSAL" 150 || { docker logs --tail 40 "$REHEARSAL" 2>&1 | tail -40; exit 1; }
  log "candidate restarted cleanly after a stop"
}

# Keeps the image just deployed, the one before it (the rollback target) and the
# runtime. Older candidates go, so the disk does not fill up with binaries.
prune_images() { # CURRENT_IMAGE
  local current previous base id removed=0
  current=$(docker image inspect "$1" --format '{{.Id}}')
  previous=$(sed -n 's/^GPT_LOAD_IMAGE=//p' "$RELEASE/env.before-switch")
  previous=$(docker image inspect "$previous" --format '{{.Id}}' 2>/dev/null || true)
  base=$(docker image inspect gpt-load-runtime:base --format '{{.Id}}' 2>/dev/null || true)
  for id in $(docker images --no-trunc -q --filter dangling=false --filter label=io.gpt-load.binary.sha256 | sort -u); do
    [[ "$id" == "$current" || "$id" == "$previous" || "$id" == "$base" ]] && continue
    docker image rm -f "$id" >/dev/null 2>&1 && removed=$((removed + 1))
  done
  log "removed $removed superseded image(s); / is $(df -h / | tail -1 | awk '{print $5}') full"
}

switch() {
  local digest tmp=/opt/gpt-load/.env.switch.tmp
  cp -a /opt/gpt-load/.env "$RELEASE/env.before-switch"
  chmod 600 "$RELEASE/env.before-switch"
  digest=$(sed -n 's/.*"immutable_image": *"\([^"]*\)".*/\1/p' "$RELEASE/delivery.json")
  [[ "$digest" == wonderyuan/gpt-load@sha256:* ]] || { echo "no built image for this release"; exit 1; }
  docker image inspect "$digest" --format 'candidate image={{.Id}}'

  # With nothing running, plain copies are a complete backup, and the image
  # being replaced (the rollback target) can be checked against the exact data
  # it would come back to.
  "${COMPOSE[@]}" stop gpt-load 2>&1 | tail -1
  rm -rf "$RELEASE/data.before-switch"
  mkdir -m 700 "$RELEASE/data.before-switch"
  cp -a /opt/gpt-load/data/gpt-load.db* "$RELEASE/data.before-switch/"
  chmod 600 "$RELEASE/data.before-switch"/*
  if ! python3 -I "$TOOLS/quota_rows.py" "$RELEASE/data.before-switch/gpt-load.db" --check; then
    "${COMPOSE[@]}" start gpt-load 2>&1 | tail -1
    wait_ready "$CONTAINER" 150 || true
    echo "the image before this release would reject the current data on a restart; nothing was switched"
    exit 1
  fi

  cp -a /opt/gpt-load/.env "$tmp"
  sed -i "s|^GPT_LOAD_IMAGE=.*|GPT_LOAD_IMAGE=$digest|" "$tmp"
  grep -qx "GPT_LOAD_IMAGE=$digest" "$tmp"
  mv "$tmp" /opt/gpt-load/.env
  log "switching to $digest"
  "${COMPOSE[@]}" up -d --no-deps gpt-load 2>&1 | tail -2
  if ! wait_ready "$CONTAINER" 150; then
    log "candidate did not become ready; rolling back"
    docker logs --tail 40 "$CONTAINER" 2>&1 | tail -40
    activate_env "$RELEASE/env.before-switch" || {
      echo "the previous image does not start either. Data from before this switch: $RELEASE/data.before-switch"
      exit 1
    }
    log "rolled back to $(sed -n 's/^GPT_LOAD_IMAGE=//p' /opt/gpt-load/.env)"
    exit 1
  fi
  log "live: $(docker exec "$CONTAINER" /app/gpt-load version)"
  # Two switch backups are enough: the one just taken and the one before it.
  local old
  for old in $(ls -dt /opt/gpt-load/releases/*/data.before-switch | tail -n +3); do rm -rf "$old"; done
  prune_images "$digest" || log "superseded images were not cleaned up"
}

verify() {
  docker inspect "$CONTAINER" \
    --format 'container status={{.State.Status}} health={{.State.Health.Status}} restarts={{.RestartCount}}'
  docker exec "$CONTAINER" /app/gpt-load version
  curl -fsS -m 10 -o /dev/null -w 'loopback /health=%{http_code}\n' http://127.0.0.1:3100/health
  curl -fsS -m 15 -o /dev/null -w 'public /health=%{http_code} in %{time_total}s\n' https://ai.yuanundo.top/health
  if api "$CONTAINER" GET /api/access-keys >/dev/null; then echo "management API=200"; else echo "management API=FAILED"; fi
  echo "error lines in the log: $(docker logs "$CONTAINER" 2>&1 | grep -c 'level=error' || true)"
}

rollback() {
  local current previous="" candidate
  current=$(sed -n 's/^GPT_LOAD_IMAGE=//p' /opt/gpt-load/.env)
  for candidate in $(ls -dt /opt/gpt-load/releases/*/env.before-switch); do
    grep -qx "GPT_LOAD_IMAGE=$current" "$candidate" && continue
    previous=$candidate
    break
  done
  [[ -n "$previous" ]] || { echo "nothing to roll back to"; exit 1; }
  log "rolling back to $(sed -n 's/^GPT_LOAD_IMAGE=//p' "$previous")"
  activate_env "$previous" || {
    echo "the previous image does not start on the current data. Data from before that switch: $(dirname "$previous")/data.before-switch"
    exit 1
  }
  log "live: $(docker exec "$CONTAINER" /app/gpt-load version)"
}

case "$ACTION" in
  image | rehearse | rehearse-keep | switch)
    [[ -n "$RELEASE" && -n "$TAG" ]] || { echo "$ACTION needs RELEASE_DIR and IMAGE_TAG" >&2; exit 2; }
    case "$ACTION" in
      rehearse) rehearse 0 ;;
      rehearse-keep) rehearse 1 ;;
      *) "$ACTION" ;;
    esac
    ;;
  stop) remove_rehearsal ;;
  verify | rollback) "$ACTION" ;;
  *) echo "unknown action: $ACTION" >&2; exit 2 ;;
esac
