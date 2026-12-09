#!/usr/bin/env bash
# Contract test for the code base image (Dockerfile.code-base).
#
# Usage: test-code-base-image.sh <image>

# The check commands expand in the image, not in this shell.
# shellcheck disable=SC2016
set -euo pipefail

if [[ $# -ne 1 ]]; then
	echo "usage: $0 <image>" >&2
	exit 1
fi
IMAGE="$1"
DAEMON_PORT=8081
HEALTH_ATTEMPTS=50
EXIT_ATTEMPTS=50

for cmd in docker curl; do
	if ! command -v "$cmd" >/dev/null 2>&1; then
		echo "missing required command: $cmd" >&2
		exit 1
	fi
done

work="$(mktemp -d)"
containers=()
cleanup() {
	if [[ ${#containers[@]} -gt 0 ]]; then
		docker rm -f "${containers[@]}" >/dev/null 2>&1 || true
	fi
	rm -rf "$work"
}
trap cleanup EXIT

fail() {
	echo "ERROR: $*" >&2
	exit 1
}

# Fails unless a shell command prints the wanted output. The command runs in
# the image with the user and directory the image sets, after the docker run
# flags given as extra arguments.
expect_output() {
	local description=$1 want=$2 command=$3 got
	shift 3
	if ! got="$(docker run --rm --network none "$@" "$IMAGE" sh -c "$command")"; then
		fail "${description}: the check command failed"
	fi
	if [[ "$got" != "$want" ]]; then
		fail "${description}: want '${want}', got '${got}'"
	fi
}

# Reports whether a container stops by itself within EXIT_ATTEMPTS polls.
stopped() {
	local attempt
	for ((attempt = 0; attempt < EXIT_ATTEMPTS; attempt++)); do
		if [[ "$(docker inspect --format '{{.State.Running}}' "$1")" == false ]]; then
			return 0
		fi
		sleep 0.2
	done
	return 1
}

# The flags the Docker runtime gives each sandbox container
# (dockerContainerCreateArgs in internal/runner/runtime/docker).
RUNNER_FLAGS=(--init --user 1000:1000 --env HOME=/home/user
	--env PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
	--cap-drop ALL --security-opt no-new-privileges)

echo "==> User, home and work directory"
expect_output "user" "1000:1000" 'echo "$(id -u):$(id -g)"'
expect_output "home" "/home/user" 'echo "$HOME"'
expect_output "working directory" "/work" 'pwd'
expect_output "/work owner and mode" "1000:1000 700" 'stat -c "%u:%g %a" /work'
expect_output "/home/user owner" "1000:1000" 'stat -c "%u:%g" /home/user'

echo "==> Runtime registry path"
expect_output "CODE_DAEMON_RUNTIMES_FILE" "/mnt/code-runtime/runtimes.json" 'echo "$CODE_DAEMON_RUNTIMES_FILE"'
expect_output "/mnt/code-runtime" "empty" 'test -d /mnt/code-runtime && test -z "$(ls -A /mnt/code-runtime)" && echo empty'

echo "==> No Node.js, no setuid files, Node.js libraries present"
# One name for each call: with more, dash reports only the last name.
for program in node nodejs npm; do
	expect_output "${program} on PATH" "absent" "command -v ${program} >/dev/null || echo absent"
done
# As root: the image user cannot read every directory.
expect_output "Node.js files" "" 'find / -xdev -type f \( -name node -o -name nodejs -o -name npm -o -name npx \) -perm /111' --user 0:0
expect_output "setuid files" "" 'find / -xdev -perm /4000 -type f' --user 0:0
for library in libstdc++.so.6 libgcc_s.so.1; do
	expect_output "$library" "present" "ldconfig -p | grep -qF '${library} ' && echo present"
done

echo "==> The daemon refuses to start without a runtime registry"
container="$(docker run --detach --network none "${RUNNER_FLAGS[@]}" "$IMAGE")"
containers+=("$container")
if ! stopped "$container"; then
	fail "the daemon started without /mnt/code-runtime/runtimes.json"
fi
if ! docker logs "$container" 2>&1 | grep -q '"msg":"load code runtime"'; then
	docker logs "$container" >&2 || true
	fail "the daemon did not report the missing runtime registry"
fi

echo "==> The daemon is healthy with a runtime registry"
# The daemon starts the runtime at the first task, so the command need not exist.
printf '{"n8n-js": {"command": ["/mnt/code-runtime/bin/node"]}}\n' >"${work}/runtimes.json"
# docker cp keeps the mode, and the image user must read the file.
chmod 0644 "${work}/runtimes.json"
container="$(docker create --publish "127.0.0.1::${DAEMON_PORT}" "${RUNNER_FLAGS[@]}" "$IMAGE")"
containers+=("$container")
docker cp --quiet "${work}/runtimes.json" "${container}:/mnt/code-runtime/runtimes.json"
docker start "$container" >/dev/null
address="$(docker port "$container" "${DAEMON_PORT}/tcp" | head -n 1)"

healthy=false
for ((attempt = 0; attempt < HEALTH_ATTEMPTS; attempt++)); do
	if curl -fsS --max-time 2 -o /dev/null "http://${address}/healthz" 2>/dev/null; then
		healthy=true
		break
	fi
	sleep 0.2
done
if [[ "$healthy" != true ]]; then
	docker logs "$container" >&2 || true
	fail "the daemon did not answer /healthz on ${address}"
fi

echo "OK: ${IMAGE} obeys the code base image contract"
