#!/usr/bin/env bash
set -euo pipefail

image="${1:-voice-editor:dev}"
temporary="$(mktemp -d)"
workspace="$temporary/workspace"
mkdir "$workspace"
container_name="voice-editor-smoke-${RANDOM}-${RANDOM}"
origin="http://127.0.0.1:38080"
token="voice-editor-ci-session-token-32-characters"

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    docker logs "$container_name" || true
  fi
  docker rm --force "$container_name" >/dev/null 2>&1 || true
  rm -rf "$temporary"
  exit "$status"
}
trap cleanup EXIT

printf '# Goal\n\nInitial document.\n' > "$workspace/goals.md"
docker run --detach --rm --init --name "$container_name" \
  --cap-drop ALL --user "$(id -u):$(id -g)" \
  --security-opt seccomp=unconfined \
  --security-opt "apparmor=${VOICE_EDITOR_CI_APPARMOR_PROFILE:-unconfined}" \
  --publish 127.0.0.1:38080:8080 \
  --volume "$workspace:/workspace" \
  --env "VOICE_EDITOR_TOKEN=$token" \
  "$image" serve --workspace /workspace --listen :8080 --origin "$origin" >/dev/null

curl --fail --silent --show-error --retry 30 --retry-delay 1 --retry-connrefused \
  "$origin/healthz" >/dev/null
curl --fail --silent --show-error "$origin/" | grep '<div id="app"'
docker exec "$container_name" codex --version
docker exec "$container_name" sh -c '! command -v node'

# Exercise the native sandbox without a model or API key: only the staging
# directory may be written even though the container can write /workspace.
docker exec "$container_name" mkdir -p /tmp/voice-editor-sandbox-smoke
docker exec "$container_name" codex sandbox --permission-profile smoke \
  -c 'permissions.smoke.extends=":workspace"' \
  -c 'permissions.smoke.filesystem={":slash_tmp"="read",":tmpdir"="read"}' \
  -c 'permissions.smoke.network.enabled=false' \
  -C /tmp/voice-editor-sandbox-smoke -- sh -c '
    printf allowed > allowed.md
    for path in /workspace/escape.md /tmp/voice-editor-outside.md; do
      if printf forbidden > "$path"; then
        echo "sandbox allowed an out-of-scope write: $path" >&2
        exit 1
      fi
    done
  '
docker exec "$container_name" test -f /tmp/voice-editor-sandbox-smoke/allowed.md
docker exec "$container_name" test ! -e /tmp/voice-editor-outside.md
test ! -e "$workspace/escape.md"

# File APIs require the launch session even on the loopback interface.
test "$(curl --silent --output /dev/null --write-out '%{http_code}' "$origin/api/state")" = 401
curl --fail --silent --show-error --cookie-jar "$temporary/cookies" \
  --header "Origin: $origin" --header 'Content-Type: application/json' \
  --data "{\"token\":\"$token\"}" "$origin/api/session" >/dev/null
curl --fail --silent --show-error --cookie "$temporary/cookies" \
  "$origin/api/document?path=goals.md" > "$temporary/document.json"
python3 - "$temporary" <<'PY'
import json
import pathlib
import sys

workspace = pathlib.Path(sys.argv[1])
document = json.loads((workspace / "document.json").read_text())
assert "Initial document." in document["content"]
document["content"] = "# Goal\n\nSaved through the browser API.\n"
(workspace / "save.json").write_text(json.dumps(document))
PY
curl --fail --silent --show-error --cookie "$temporary/cookies" \
  --request PUT --header "Origin: $origin" --header 'Content-Type: application/json' \
  --data-binary "@$temporary/save.json" "$origin/api/document" >/dev/null
grep -q 'Saved through the browser API.' "$workspace/goals.md"
docker stop "$container_name" >/dev/null
grep -q 'Saved through the browser API.' "$workspace/goals.md"
