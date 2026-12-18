#!/bin/sh
# Smoke test against a deployed or local sandbox API.
#
# Uses SANDBOX_API_KEY as an admin key to mint a tenant API key, then runs
# create (ephemeral) → exec → guest clock → resolv.conf → DNS → HTTPS →
# file write/read → bulk upload → delete with that tenant key (not the admin
# key). It then creates one sandbox with egress "public" (same guest checks) and
# one with egress "none" (direct IP, DNS and HTTPS must all be blocked while exec
# still works). Then it publishes a one-file shared volume with the admin key,
# attaches it to a sandbox with the tenant key (the file reads, a write is
# refused) and deletes both. A service without shared volumes skips that part.
# Last, it creates a second sandbox and repeats the guest checks (on Firecracker,
# this goes through the snapshot restore path).
#
# Environment:
#   SANDBOX_API_BASE       — API base URL (required unless set in env file or
#                            SMOKE_PORT_FORWARD=1)
#   SANDBOX_API_KEY        — admin X-Api-Key (optional if kubectl secret vars are set)
#   SMOKE_ENV_FILE         — Env file to source (default: none)
#   SMOKE_DEV_ENV_FILE     — Alias for SMOKE_ENV_FILE (backward compatible)
#   SMOKE_ENV              — Load scripts/smoke-sandbox.<env>.env (e.g. dev, stage, prod)
#   SMOKE_PORT_FORWARD     — Set to 1 to reach the API through kubectl port-forward
#                            instead of SANDBOX_API_BASE (which is then ignored), for
#                            an API that only accepts traffic from inside its network
#   KUBE_CONTEXT           — kubectl context (required with SMOKE_PORT_FORWARD=1,
#                            otherwise defaults to the current context)
#   KUBE_NAMESPACE         — Kubernetes namespace for API key secret and port-forward
#   KUBE_AUTH_SECRET       — Secret name
#   KUBE_AUTH_SECRET_KEY   — Secret data key (comma-separated keys; first is used)
#   KUBE_API_SERVICE       — API Service to port-forward to (default: the one labelled
#                            app.kubernetes.io/name=n8n-sandbox-service and
#                            app.kubernetes.io/component=api in KUBE_NAMESPACE)
#   KUBE_API_PORT          — Service port, name or number (default: http)
#   SMOKE_VERBOSE          — Set to 1 to print full exec NDJSON streams
#   SMOKE_EXEC_TIMEOUT_MS  — Exec timeout in ms (default: 60000)
#   SMOKE_REQUIRE_VOLUMES  — Set to 1 to fail, not skip, the shared volume checks when the
#                            service has no volume store
# `local` is not in POSIX, but every sh this runs under (dash, ash, bash) has it.
# shellcheck disable=SC3043
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"

if [ -n "${SMOKE_ENV:-}" ]; then
	PRESET_FILE="${SCRIPT_DIR}/smoke-sandbox.${SMOKE_ENV}.env"
	if [ -f "${PRESET_FILE}" ]; then
		SMOKE_ENV_FILE="${PRESET_FILE}"
	fi
fi

ENV_FILE="${SMOKE_ENV_FILE:-${SMOKE_DEV_ENV_FILE:-}}"
if [ -n "${ENV_FILE}" ] && [ -f "${ENV_FILE}" ]; then
	set -a
	# shellcheck disable=SC1090
	. "${ENV_FILE}"
	set +a
fi

BASE="${SANDBOX_API_BASE:-}"
ADMIN_KEY="${SANDBOX_API_KEY:-}"
KEY=""
TENANT_ID=""
EXEC_TIMEOUT_MS="${SMOKE_EXEC_TIMEOUT_MS:-60000}"
# A guest whose clock a snapshot restore did not advance is off by the
# snapshot's age, hours rather than seconds.
CLOCK_TOLERANCE_S=30
SMOKE_FILE_PATH="/tmp/n8n-sandbox-smoke.txt"
SMOKE_FILE_CONTENT="smoke-$(date -u +%Y%m%dT%H%M%SZ)"
SMOKE_ARCHIVE_DIR="/tmp/n8n-sandbox-smoke-archive"
# Content and name are unique per run: a digest holds one name for good.
SMOKE_VOLUME_CONTENT="${SMOKE_FILE_CONTENT}-$$"
SMOKE_VOLUME_NAME="smoke-$(date -u +%Y%m%dt%H%M%Sz)-$$"

PORT_FORWARD="${SMOKE_PORT_FORWARD:-0}"
if [ -z "${BASE}" ] && [ "${PORT_FORWARD}" != "1" ]; then
	echo "SANDBOX_API_BASE is required (set it directly or via SMOKE_ENV_FILE / SMOKE_ENV, or set SMOKE_PORT_FORWARD=1)" >&2
	exit 1
fi
if [ "${PORT_FORWARD}" = "1" ]; then
	if ! command -v kubectl >/dev/null 2>&1; then
		echo "kubectl is required with SMOKE_PORT_FORWARD=1" >&2
		exit 1
	fi
	# No fallback to the current context: it names the target here.
	if [ -z "${KUBE_CONTEXT:-}" ] || [ -z "${KUBE_NAMESPACE:-}" ]; then
		echo "KUBE_CONTEXT and KUBE_NAMESPACE are required with SMOKE_PORT_FORWARD=1" >&2
		exit 1
	fi
fi

if ! command -v curl >/dev/null 2>&1; then
	echo "curl is required" >&2
	exit 1
fi
if ! command -v jq >/dev/null 2>&1; then
	echo "jq is required" >&2
	exit 1
fi

CURL_COMMON="-fsS"
case "${BASE}" in
https://*)
	CURL_COMMON="${CURL_COMMON} --tlsv1.2 --http1.1"
	;;
esac

kube() {
	if [ -n "${KUBE_CONTEXT:-}" ]; then
		kubectl --context "${KUBE_CONTEXT}" "$@"
	else
		kubectl "$@"
	fi
}

if [ -z "${ADMIN_KEY}" ]; then
	if ! command -v kubectl >/dev/null 2>&1; then
		echo "SANDBOX_API_KEY or kubectl is required" >&2
		exit 1
	fi
	NAMESPACE="${KUBE_NAMESPACE:?KUBE_NAMESPACE is required when SANDBOX_API_KEY is not set}"
	AUTH_SECRET="${KUBE_AUTH_SECRET:?KUBE_AUTH_SECRET is required when SANDBOX_API_KEY is not set}"
	AUTH_SECRET_KEY="${KUBE_AUTH_SECRET_KEY:?KUBE_AUTH_SECRET_KEY is required when SANDBOX_API_KEY is not set}"
	ADMIN_KEY="$(kube -n "${NAMESPACE}" get secret "${AUTH_SECRET}" -o "jsonpath={.data.${AUTH_SECRET_KEY}}" | base64 -d | cut -d, -f1)"
	if [ -z "${ADMIN_KEY}" ]; then
		echo "could not read API key from secret/${AUTH_SECRET} key ${AUTH_SECRET_KEY}" >&2
		exit 1
	fi
fi

sid=""
sid2=""
volume_digest=""
volumes_skipped=0
# The run has SECTION_TOTAL sections. Each ends with a result and a time, which the
# summary lists.
SECTION_TOTAL=6
section_number=0
section_title=""
section_result="ok"
section_started=0
smoke_started="$(date +%s)"
summary_lines=""
summary_printed=0
nl='
'
# Colors: on a terminal, or with FORCE_COLOR when a wrapper pipes the output.
# NO_COLOR (https://no-color.org) turns them off.
color_bold=""
color_red=""
color_green=""
color_yellow=""
color_heading=""
color_gray=""
color_reset=""
color_on=0
if [ -n "${FORCE_COLOR:-}" ] && [ "${FORCE_COLOR}" != "0" ]; then
	color_on=1
elif [ -t 1 ] && [ -t 2 ] && [ "${TERM:-dumb}" != "dumb" ]; then
	color_on=1
fi
if [ "${color_on}" = "1" ] && [ -z "${NO_COLOR:-}" ]; then
	escape="$(printf '\033')"
	color_bold="${escape}[1m"
	color_red="${escape}[31m"
	color_green="${escape}[32m"
	color_yellow="${escape}[33m"
	color_heading="${escape}[94m"
	color_gray="${escape}[38;5;245m"
	color_reset="${escape}[0m"
fi
tmp_files=""
archive_src=""
pf_pid=""
pf_service=""
pf_error=""

# A publish keeps running after its client leaves, and a delete answers 409
# until it ends. 204 and 404 both mean nothing is left. A one-file tar builds
# in seconds, so 12 polls of 5 s are enough.
delete_volume_when_published() {
	local http_code="" attempt=0

	while [ "${attempt}" -lt 12 ]; do
		attempt=$((attempt + 1))
		http_code="$(
			# shellcheck disable=SC2086
			curl ${CURL_COMMON} -o /dev/null -w "%{http_code}" -X DELETE \
				"${BASE}/shared-volumes/${volume_digest}" -H "X-Api-Key: ${ADMIN_KEY}" 2>/dev/null || true
		)"
		[ "${http_code}" = "409" ] || return 0
		sleep 5
	done
	printf 'cleanup: delete by hand: shared volume %s (still being published)\n' "${volume_digest}" >&2 || true
}

cleanup() {
	local status=$? section_end=FAILED
	if [ "${status}" != "0" ]; then
		case "${status}" in
		129 | 130 | 143) section_end=interrupted ;;
		esac
		section_close "${section_end}"
		print_summary
	fi
	# Ctrl-C, a closed terminal or a CI cancel signals the whole process group,
	# kubectl included. Reopen the port-forward so the deletes below still reach
	# the API (or whenever it died mid-run, e.g. on an API pod restart).
	if [ -n "${pf_pid}" ] && [ -n "${sid}${sid2}${KEY}${TENANT_ID}${volume_digest}" ] &&
		{ ! kill -0 "${pf_pid}" 2>/dev/null ||
			! curl -fs -o /dev/null --noproxy 127.0.0.1 --max-time 5 "${BASE}/healthz"; }; then
		kill "${pf_pid}" 2>/dev/null || true
		if ! open_port_forward; then
			# Send no keys to the old port: something else may listen there now.
			printf 'cleanup: %s\n' "${pf_error}" >&2 || true
			left_sids="${sid}${sid2:+ ${sid2}}"
			printf 'cleanup: delete by hand: tenant %s and its sandboxes (%s)\n' \
				"${TENANT_ID:-<none>}" "${left_sids:-none known}" >&2 || true
			[ -z "${volume_digest}" ] ||
				printf 'cleanup: delete by hand: shared volume %s\n' "${volume_digest}" >&2 || true
			sid=""
			sid2=""
			volume_digest=""
			KEY=""
			TENANT_ID=""
		fi
	fi
	# Known IDs from this run (may be empty if interrupted mid-create).
	for cleanup_sid in ${sid} ${sid2}; do
		[ -n "${cleanup_sid}" ] || continue
		# shellcheck disable=SC2086
		curl ${CURL_COMMON} -o /dev/null -X DELETE "${BASE}/sandboxes/${cleanup_sid}" -H "X-Api-Key: ${KEY:-${ADMIN_KEY}}" >/dev/null 2>&1 || true
	done
	# Sweep any remaining sandboxes for this tenant (e.g. create returned on
	# server but sid was never assigned locally) so tenant delete is not 409.
	if [ -n "${KEY}" ]; then
		list_json="$(
			# shellcheck disable=SC2086
			curl ${CURL_COMMON} "${BASE}/sandboxes" -H "X-Api-Key: ${KEY}" 2>/dev/null || true
		)"
		ids="$(printf '%s' "${list_json}" | jq -r '.[].id // empty' 2>/dev/null || true)"
		for cleanup_sid in ${ids}; do
			[ -n "${cleanup_sid}" ] || continue
			# shellcheck disable=SC2086
			curl ${CURL_COMMON} -o /dev/null -X DELETE "${BASE}/sandboxes/${cleanup_sid}" -H "X-Api-Key: ${KEY}" >/dev/null 2>&1 || true
		done
	fi
	if [ -n "${TENANT_ID}" ]; then
		# shellcheck disable=SC2086
		curl ${CURL_COMMON} -o /dev/null -X DELETE "${BASE}/admin/tenants/${TENANT_ID}" -H "X-Api-Key: ${ADMIN_KEY}" >/dev/null 2>&1 || true
	fi
	if [ -n "${volume_digest}" ]; then
		delete_volume_when_published
	fi
	# Last: the deletes above go through the forwarded port.
	if [ -n "${pf_pid}" ]; then
		kill "${pf_pid}" 2>/dev/null || true
		wait "${pf_pid}" 2>/dev/null || true
		pf_pid=""
	fi
	if [ -n "${tmp_files}" ]; then
		# shellcheck disable=SC2086
		rm -f ${tmp_files}
	fi
	if [ -n "${archive_src}" ]; then
		rm -rf "${archive_src}"
	fi
}
trap cleanup EXIT
# Signals end the run; cleanup then runs once, from the EXIT trap.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

mktemp_track() {
	local f
	f="$(mktemp)"
	tmp_files="${tmp_files} ${f}"
	printf '%s' "${f}"
}

step() {
	printf '%s==>%s %s\n' "${color_bold}" "${color_reset}" "$*"
}

fail() {
	printf '%ssmoke failed%s: %s%s\n' "${color_red}" "${section_title:+ in section ${section_number}/${SECTION_TOTAL} (${section_title})}" "$*" "${color_reset}" >&2
	exit 1
}

# Starts a section: closes the one before and prints a heading.
section() {
	section_close
	section_number=$((section_number + 1))
	section_title="$1"
	section_result="ok"
	section_started="$(date +%s)"
	printf '\n%s%s[%s/%s] %s%s\n' "${color_bold}" "${color_heading}" "${section_number}" "${SECTION_TOTAL}" "${section_title}" "${color_reset}"
}

# Adds the open section to the summary, with its result (or the one given) and time.
section_close() {
	local result="${1:-${section_result}}" result_color

	[ -n "${section_title}" ] || return 0
	case "${result}" in
	ok) result_color="${color_green}" ;;
	skipped | interrupted) result_color="${color_yellow}" ;;
	*) result_color="${color_red}" ;;
	esac
	summary_lines="${summary_lines}$(printf '    %s. %-16s %s%-12s%s %s%ss%s' "${section_number}" "${section_title}" "${result_color}" "${result}" "${color_reset}" "${color_gray}" "$(($(date +%s) - section_started))" "${color_reset}")${nl}"
	section_title=""
}

print_summary() {
	[ "${summary_printed}" = "0" ] || return 0
	summary_printed=1
	printf '\n%s==> summary%s\n%s    %stotal: %ss%s\n' "${color_bold}" "${color_reset}" "${summary_lines}" "${color_gray}" "$(($(date +%s) - smoke_started))" "${color_reset}"
}

# Runs kubectl port-forward to pf_service in the background and points BASE at
# the free local port kubectl picks. Returns 1 with pf_error set if kubectl
# exits or is not ready in time; cleanup stops whatever is left.
open_port_forward() {
	local log local_port="" waited=0

	# Not mktemp_track: that runs in a subshell and cannot record the file.
	log="$(mktemp)"
	tmp_files="${tmp_files} ${log}"
	# Not through kube(): $! must be kubectl itself so cleanup can stop it.
	kubectl --context "${KUBE_CONTEXT}" -n "${KUBE_NAMESPACE}" \
		port-forward "svc/${pf_service}" ":${KUBE_API_PORT:-http}" </dev/null >"${log}" 2>&1 &
	pf_pid=$!

	while [ -z "${local_port}" ]; do
		local_port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) .*/\1/p' "${log}" | head -n 1)"
		[ -n "${local_port}" ] && break
		if ! kill -0 "${pf_pid}" 2>/dev/null; then
			pf_error="port-forward exited: $(cat "${log}")"
			return 1
		fi
		if [ "${waited}" -ge 30 ]; then
			pf_error="port-forward not ready after 30s: $(cat "${log}")"
			return 1
		fi
		sleep 1
		waited=$((waited + 1))
	done

	BASE="http://127.0.0.1:${local_port}"
	# The forward is local: an http_proxy must not see it, nor the keys sent on it.
	CURL_COMMON="-fsS --noproxy 127.0.0.1"
}

# The API Service is named after the Helm release, so unless KUBE_API_SERVICE
# names it, find it by the chart's labels.
start_port_forward() {
	local selector="app.kubernetes.io/name=n8n-sandbox-service,app.kubernetes.io/component=api"
	local found

	pf_service="${KUBE_API_SERVICE:-}"
	if [ -z "${pf_service}" ]; then
		found="$(kube -n "${KUBE_NAMESPACE}" get service -l "${selector}" -o name)" ||
			fail "could not list Services in namespace ${KUBE_NAMESPACE}"
		case "$(printf '%s' "${found}" | grep -c .)" in
		1) pf_service="${found#service/}" ;;
		0) fail "no Service matching ${selector} in namespace ${KUBE_NAMESPACE}; set KUBE_API_SERVICE" ;;
		*) fail "several Services match ${selector} in namespace ${KUBE_NAMESPACE}; set KUBE_API_SERVICE" ;;
		esac
	fi

	step "port-forward svc/${pf_service} ${KUBE_API_PORT:-http} (context ${KUBE_CONTEXT}, namespace ${KUBE_NAMESPACE})"
	open_port_forward || fail "${pf_error}"
	printf '    %s%s%s\n' "${color_gray}" "${BASE}" "${color_reset}"
}

api_curl() {
	# shellcheck disable=SC2086
	curl ${CURL_COMMON} "$@" -H "X-Api-Key: ${KEY}"
}

api_json() {
	# shellcheck disable=SC2086
	curl ${CURL_COMMON} "$@" -H "X-Api-Key: ${KEY}" -H "Content-Type: application/json"
}

exec_exit_code() {
	local out="$1"
	jq -se 'map(select(.type=="exit")) | last | .exit_code // -1' "${out}"
}

exec_stdout() {
	local out="$1"
	jq -rse 'map(select(.type=="stdout")) | map(.data) | join("")' "${out}"
}

trim_output() {
	printf '%s' "$1" | tr -d '\r\n' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//'
}

print_exec_verbose() {
	local out="$1"
	if [ "${SMOKE_VERBOSE:-0}" != "1" ]; then
		return 0
	fi
	while IFS= read -r line || [ -n "${line}" ]; do
		[ -z "${line}" ] && continue
		printf '%s\n' "${line}" | jq .
	done <"${out}"
}

assert_exec() {
	local label="$1"
	local command="$2"
	local want_exit="${3:-0}"
	local target_sid="${4:-$sid}"
	local out
	local got_exit got_stdout
	local attempt=0

	out="$(mktemp_track)"
	got_exit=""
	while [ "${attempt}" -lt 5 ]; do
		attempt=$((attempt + 1))
		if api_json -N -X POST "${BASE}/sandboxes/${target_sid}/executions" \
			-d "{\"command\":$(jq -n --arg c "${command}" '$c'),\"timeout_ms\":${EXEC_TIMEOUT_MS}}" >"${out}" &&
			jq -se 'map(select(.type=="exit")) | length > 0' "${out}" >/dev/null 2>&1; then
			got_exit="$(trim_output "$(exec_exit_code "${out}")")"
			if [ "${got_exit}" = "${want_exit}" ]; then
				break
			fi
		fi
		sleep 2
	done

	print_exec_verbose "${out}"

	if [ "${got_exit:-}" != "${want_exit}" ]; then
		fail "${label}: exit ${got_exit:-<missing>}, want ${want_exit}"
	fi

	got_stdout="$(exec_stdout "${out}")"
	printf '    %s: %sok%s' "${label}" "${color_green}" "${color_reset}"
	if [ -n "${got_stdout}" ]; then
		printf ' %s(%s)%s' "${color_gray}" "$(printf '%s' "${got_stdout}" | tr '\n' ' ' | sed 's/  */ /g' | sed 's/ $//')" "${color_reset}"
	fi
	printf '\n'
}

create_sandbox() {
	local label="$1"
	# Optional egress mode; omitted from the request when empty, in which case
	# the API default (public) is expected back.
	local egress="${2:-}"
	# Optional JSON array for the request's volumes.
	local volumes="${3:-}"
	local body='{"ephemeral":true}'
	local create_json="" attempt=0 new_sid="" ephemeral="" got_egress=""

	if [ -n "${egress}" ]; then
		body="{\"ephemeral\":true,\"egress\":\"${egress}\"}"
	fi
	if [ -n "${volumes}" ]; then
		body="$(printf '%s' "${body}" | jq -c --argjson volumes "${volumes}" '. + {volumes: $volumes}')"
	fi

	printf '%s==>%s %s\n' "${color_bold}" "${color_reset}" "${label}" >&2
	while [ "${attempt}" -lt 5 ]; do
		attempt=$((attempt + 1))
		if create_json="$(api_json -X POST "${BASE}/sandboxes" -d "${body}" 2>/dev/null)"; then
			break
		fi
		sleep 2
	done
	if [ -z "${create_json}" ]; then
		fail "${label}: request failed after retries"
	fi
	new_sid="$(printf '%s' "${create_json}" | jq -r .id)"
	if [ -z "${new_sid}" ] || [ "${new_sid}" = "null" ]; then
		fail "${label}: missing id"
	fi
	ephemeral="$(printf '%s' "${create_json}" | jq -r .ephemeral)"
	if [ "${ephemeral}" != "true" ]; then
		fail "${label}: ephemeral ${ephemeral:-<missing>}, want true"
	fi
	got_egress="$(printf '%s' "${create_json}" | jq -r .egress)"
	if [ "${got_egress}" != "${egress:-public}" ]; then
		fail "${label}: egress ${got_egress:-<missing>}, want ${egress:-public}"
	fi
	printf '    %ssandbox_id: %s (ephemeral, egress: %s)%s\n' "${color_gray}" "${new_sid}" "${got_egress}" "${color_reset}" >&2
	printf '%s' "${new_sid}"
}

delete_sandbox() {
	local target_sid="$1"
	local label="$2"
	local http_code=""

	step "${label}"
	http_code="$(trim_output "$(api_curl -o /dev/null -w "%{http_code}" -X DELETE "${BASE}/sandboxes/${target_sid}")")"
	if [ "${http_code}" != "204" ]; then
		fail "${label}: HTTP ${http_code}, want 204"
	fi
	printf '    delete: %s\n' "${http_code}"
	if [ "${target_sid}" = "${sid}" ]; then
		sid=""
	fi
	if [ "${target_sid}" = "${sid2}" ]; then
		sid2=""
	fi
}

write_file() {
	local path="$1"
	local content="$2"
	local target_sid="${3:-$sid}"
	local http_code

	http_code="$(trim_output "$(
		printf '%s' "${content}" | api_curl -o /dev/null -w "%{http_code}" -X PUT \
			"${BASE}/sandboxes/${target_sid}/files?path=${path}" \
			-H "Content-Type: application/octet-stream" \
			--data-binary @-
	)")"
	if [ "${http_code}" != "200" ]; then
		fail "file write ${path}: HTTP ${http_code}, want 200"
	fi
}

read_file() {
	local path="$1"
	local target_sid="${2:-$sid}"
	api_curl "${BASE}/sandboxes/${target_sid}/files/content?path=${path}"
}

# A Firecracker guest restored from a snapshot keeps the snapshot's wall clock
# unless KVM advances it, which depends on the runner host. The guest's time has
# to fall inside the local window around the exec that reads it.
assert_guest_clock() {
	local target_sid="$1"
	local label="${2:-}guest clock"
	local out before="" after="" guest="" skew=0 attempt=0

	# Not mktemp_track: that runs in a subshell and cannot record the file.
	out="$(mktemp)"
	tmp_files="${tmp_files} ${out}"
	while [ "${attempt}" -lt 5 ]; do
		attempt=$((attempt + 1))
		before="$(date -u +%s)"
		if api_json -N -X POST "${BASE}/sandboxes/${target_sid}/executions" \
			-d "{\"command\":\"date -u +%s\",\"timeout_ms\":${EXEC_TIMEOUT_MS}}" >"${out}" &&
			[ "$(trim_output "$(exec_exit_code "${out}" 2>/dev/null)")" = "0" ]; then
			after="$(date -u +%s)"
			guest="$(trim_output "$(jq -rs 'map(select(.type=="stdout")) | map(.data) | join("")' "${out}")")"
			break
		fi
		sleep 2
	done

	print_exec_verbose "${out}"

	if [ -z "${after}" ]; then
		fail "${label}: exec failed after retries"
	fi
	case "${guest}" in
	'' | *[!0-9]*) fail "${label}: guest printed ${guest:-nothing}, want Unix seconds" ;;
	esac
	if [ "${guest}" -lt "${before}" ]; then
		skew=$((guest - before))
	elif [ "${guest}" -gt "${after}" ]; then
		skew=$((guest - after))
	fi
	if [ "${skew#-}" -gt "${CLOCK_TOLERANCE_S}" ]; then
		fail "${label}: guest is off the local clock by ${skew}s, more than ${CLOCK_TOLERANCE_S}s"
	fi
	printf '    %s: %sok%s %s(off by %ss)%s\n' "${label}" "${color_green}" "${color_reset}" "${color_gray}" "${skew}" "${color_reset}"
}

# Uploads two files as one gzipped tar, one of them in directories the archive
# does not list, and reads both back.
assert_archive_upload() {
	local target_sid="$1"
	local dest="$2"
	local names="top.txt nested/dir/file.txt"
	local name archive resp http_code got want downloaded want_files=0 want_bytes=0

	archive="$(mktemp)"
	resp="$(mktemp)"
	tmp_files="${tmp_files} ${archive} ${resp}"
	archive_src="$(mktemp -d)"
	mkdir -p "${archive_src}/nested/dir"
	for name in ${names}; do
		printf '%s' "${SMOKE_FILE_CONTENT} ${name}" >"${archive_src}/${name}"
		want_files=$((want_files + 1))
		want_bytes=$((want_bytes + $(wc -c <"${archive_src}/${name}")))
	done
	# COPYFILE_DISABLE keeps macOS tar from adding a ._ entry per file.
	# shellcheck disable=SC2086
	COPYFILE_DISABLE=1 tar -czf "${archive}" -C "${archive_src}" ${names}
	rm -rf "${archive_src}"
	archive_src=""

	http_code="$(trim_output "$(
		api_curl -o "${resp}" -w "%{http_code}" -X POST \
			"${BASE}/sandboxes/${target_sid}/files/archive?path=${dest}" \
			-H "Content-Type: application/gzip" \
			--data-binary "@${archive}"
	)")"
	if [ "${http_code}" != "200" ]; then
		fail "bulk upload: HTTP ${http_code}, want 200"
	fi
	got="$(jq -c '{files, bytes}' "${resp}" 2>/dev/null || true)"
	want="{\"files\":${want_files},\"bytes\":${want_bytes}}"
	if [ "${got}" != "${want}" ]; then
		fail "bulk upload: response ${got:-<not JSON>}, want ${want}"
	fi

	for name in ${names}; do
		downloaded="$(read_file "${dest}/${name}" "${target_sid}")" ||
			fail "bulk upload: read ${dest}/${name} failed"
		if [ "${downloaded}" != "${SMOKE_FILE_CONTENT} ${name}" ]; then
			fail "bulk upload: ${dest}/${name} read back as ${downloaded:-<empty>}"
		fi
	done
	printf '    bulk upload: %sok%s %s(%s files, %s bytes)%s\n' "${color_green}" "${color_reset}" "${color_gray}" "${want_files}" "${want_bytes}" "${color_reset}"
}

run_core_guest_checks() {
	local target_sid="$1"
	local prefix="${2:-}"

	assert_exec "${prefix}warm-up" "true" 0 "${target_sid}"
	assert_guest_clock "${target_sid}" "${prefix}"
	assert_exec "${prefix}exec echo" "echo hello world" 0 "${target_sid}"
	assert_exec "${prefix}resolv.conf" "grep -E '^nameserver ' /etc/resolv.conf" 0 "${target_sid}"
	assert_exec "${prefix}dns resolve" "getent ahostsv4 example.com | head -1 | awk '{print \$1}'" 0 "${target_sid}"
	assert_exec "${prefix}https example.com" "curl -fsSL -o /dev/null --max-time 20 https://example.com/" 0 "${target_sid}"
}

# A sealed sandbox must still answer exec, but reach nothing outside: a public
# address dialled directly (independent of DNS), DNS itself, and a name over
# HTTPS. Each probe is inverted so exit 0 means "blocked", which is what
# assert_exec retries towards.
run_no_egress_guest_checks() {
	local target_sid="$1"
	local prefix="${2:-}"

	assert_exec "${prefix}exec still works" "echo sealed" 0 "${target_sid}"
	assert_exec "${prefix}direct ip blocked" "! curl -s -o /dev/null --connect-timeout 3 http://1.1.1.1:80/" 0 "${target_sid}"
	assert_exec "${prefix}dns blocked" "! getent ahostsv4 example.com >/dev/null" 0 "${target_sid}"
	assert_exec "${prefix}https blocked" "! curl -s -o /dev/null --max-time 10 https://example.com/" 0 "${target_sid}"
}

sha256_hex() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	else
		shasum -a 256 "$1" | cut -d' ' -f1
	fi
}

# Publishes a tar with one file as a shared volume, with the admin key, and
# checks that it is listed. Returns 1 when the service has no volume store,
# unless SMOKE_REQUIRE_VOLUMES=1. Only the 501 reason volume_store_disabled
# counts as that. Any other answer fails, so a broken route, a proxy in the way,
# a missing permission or a service from before shared volumes is not a skip.
# A busy runner or a full publish slot answers 503 or 429: try again.
publish_smoke_volume() {
	local archive response curl_flags hex listed http_code="" attempt=0

	archive="$(mktemp)"
	response="$(mktemp)"
	tmp_files="${tmp_files} ${archive} ${response}"
	# Without -f, curl keeps the body of an error answer.
	curl_flags="$(printf '%s' "${CURL_COMMON}" | sed 's/^-fsS/-sS/')"
	archive_src="$(mktemp -d)"
	printf '%s' "${SMOKE_VOLUME_CONTENT}" >"${archive_src}/hello.txt"
	COPYFILE_DISABLE=1 tar -cf "${archive}" -C "${archive_src}" hello.txt
	rm -rf "${archive_src}"
	archive_src=""
	hex="$(sha256_hex "${archive}")"

	step "publish shared volume ${SMOKE_VOLUME_NAME} (admin key)"
	# Set before the upload: an interrupted or lost publish can still finish on
	# the service, and cleanup then waits for it and deletes it (a 404 if it never did).
	volume_digest="sha256:${hex}"
	while [ "${attempt}" -lt 3 ]; do
		attempt=$((attempt + 1))
		http_code="$(trim_output "$(
			# shellcheck disable=SC2086
			curl ${curl_flags} -o "${response}" -w "%{http_code}" -T "${archive}" \
				"${BASE}/shared-volumes/${volume_digest}?name=${SMOKE_VOLUME_NAME}" -H "X-Api-Key: ${ADMIN_KEY}"
		)")"
		case "${http_code}" in
		429 | 503)
			# Retry-After is 30 seconds.
			if [ "${attempt}" -lt 3 ]; then
				sleep 30
			fi
			;;
		*) break ;;
		esac
	done
	if [ "${http_code}" = "501" ] && [ "$(jq -r .reason "${response}" 2>/dev/null)" = "volume_store_disabled" ]; then
		if [ "${SMOKE_REQUIRE_VOLUMES:-0}" = "1" ]; then
			fail "publish shared volume: the service has no volume store, and SMOKE_REQUIRE_VOLUMES=1"
		fi
		printf '    %sskipped%s: the service has no volume store\n' "${color_yellow}" "${color_reset}"
		volume_digest=""
		volumes_skipped=1
		section_result="skipped"
		return 1
	fi
	case "${http_code}" in
	200 | 201) ;;
	404) fail "publish shared volume: HTTP 404, the service has no shared volume routes (a version from before they shipped?)" ;;
	*) fail "publish shared volume: HTTP ${http_code}, want 201 ($(head -c 200 "${response}"))" ;;
	esac

	listed="$(
		# shellcheck disable=SC2086
		curl ${CURL_COMMON} "${BASE}/shared-volumes/${volume_digest}" -H "X-Api-Key: ${ADMIN_KEY}" | jq -r .name
	)"
	if [ "${listed}" != "${SMOKE_VOLUME_NAME}" ]; then
		fail "shared volume ${volume_digest}: listed as ${listed:-<nothing>}, want ${SMOKE_VOLUME_NAME}"
	fi
	printf '    %spublished: %s (%s)%s\n' "${color_gray}" "${SMOKE_VOLUME_NAME}" "${volume_digest}" "${color_reset}"
}

delete_smoke_volume() {
	local http_code

	step "delete shared volume"
	http_code="$(trim_output "$(
		# shellcheck disable=SC2086
		curl ${CURL_COMMON} -o /dev/null -w "%{http_code}" -X DELETE \
			"${BASE}/shared-volumes/${volume_digest}" -H "X-Api-Key: ${ADMIN_KEY}"
	)")"
	if [ "${http_code}" != "204" ]; then
		fail "delete shared volume: HTTP ${http_code}, want 204"
	fi
	printf '    delete: %s\n' "${http_code}"
	volume_digest=""
}

# Creates a sandbox with the smoke volume and an optional one that does not
# exist, checks what the sandbox reports for both, reads the file, checks that a
# write is refused, and deletes the sandbox. Touching a read-only file system
# fails with EROFS whatever owns the folder; with the file read, that shows the
# volume is mounted read-only.
run_volume_checks() {
	local prefix="${1:-}"
	local volumes sandbox_json

	volumes="$(jq -cn --arg name "${SMOKE_VOLUME_NAME}" '[
		{name: $name, mount_path: "/mnt/smoke"},
		{name: ($name + "-missing"), mount_path: "/mnt/smoke-missing", optional: true}
	]')"
	sid="$(create_sandbox "${prefix}create sandbox (volumes)" "" "${volumes}")"
	sandbox_json="$(api_curl "${BASE}/sandboxes/${sid}")"
	if ! printf '%s' "${sandbox_json}" | jq -e --arg name "${SMOKE_VOLUME_NAME}" --arg digest "${volume_digest}" '
		(.volumes | length) == 2 and
		(.volumes[0] | .name == $name and .digest == $digest and .scope == "shared" and .attached == true) and
		(.volumes[1] | .name == ($name + "-missing") and .attached == false and .reason == "not_found")' >/dev/null; then
		fail "${prefix}volumes: unexpected volumes $(printf '%s' "${sandbox_json}" | jq -c .volumes)"
	fi
	printf '    %svolumes: %sok%s %s(attached; the missing optional one left out as not_found)%s\n' "${prefix}" "${color_green}" "${color_reset}" "${color_gray}" "${color_reset}"
	assert_exec "${prefix}volume file reads" "test \"\$(cat /mnt/smoke/hello.txt)\" = '${SMOKE_VOLUME_CONTENT}'"
	assert_exec "${prefix}volume write refused" "touch /mnt/smoke/smoke-write 2>&1 | grep -q 'Read-only file system'"
	delete_sandbox "${sid}" "${prefix}delete sandbox (volumes)"
}

section "Setup"
if [ "${PORT_FORWARD}" = "1" ]; then
	start_port_forward
fi

step "healthz"
# shellcheck disable=SC2086
curl ${CURL_COMMON} "${BASE}/healthz" >/dev/null

step "mint tenant API key (admin key)"
tenant_json="$(
	# shellcheck disable=SC2086
	curl ${CURL_COMMON} -X POST "${BASE}/admin/tenants" \
		-H "X-Api-Key: ${ADMIN_KEY}" \
		-H "Content-Type: application/json" \
		-d "{\"name\":\"smoke-$(date -u +%Y%m%dT%H%M%SZ)\"}"
)"
TENANT_ID="$(printf '%s' "${tenant_json}" | jq -r .tenant.id)"
KEY="$(printf '%s' "${tenant_json}" | jq -r .key.api_key)"
if [ -z "${TENANT_ID}" ] || [ "${TENANT_ID}" = "null" ] || [ -z "${KEY}" ] || [ "${KEY}" = "null" ]; then
	fail "mint tenant: missing tenant.id or key.api_key (${tenant_json})"
fi
printf '    %stenant_id: %s%s\n' "${color_gray}" "${TENANT_ID}" "${color_reset}"
printf '    %susing tenant API key for sandbox create/exec/delete%s\n' "${color_gray}" "${color_reset}"

section "Default sandbox"
sid="$(create_sandbox "create sandbox (tenant key)")"
run_core_guest_checks "${sid}"

step "file write/read"
write_file "${SMOKE_FILE_PATH}" "${SMOKE_FILE_CONTENT}"
downloaded="$(read_file "${SMOKE_FILE_PATH}")"
if [ "${downloaded}" != "${SMOKE_FILE_CONTENT}" ]; then
	fail "file read mismatch (got ${downloaded:-<empty>})"
fi
printf '    file write/read: %sok%s\n' "${color_green}" "${color_reset}"

assert_exec "exec reads uploaded file" "cat ${SMOKE_FILE_PATH}"

step "bulk upload (files/archive)"
assert_archive_upload "${sid}" "${SMOKE_ARCHIVE_DIR}"

delete_sandbox "${sid}" "delete sandbox"

section "Egress public"
sid="$(create_sandbox "create sandbox (egress: public)" public)"
run_core_guest_checks "${sid}" "egress public: "
delete_sandbox "${sid}" "delete sandbox (egress: public)"

section "Egress none"
sid="$(create_sandbox "create sandbox (egress: none)" none)"
run_no_egress_guest_checks "${sid}" "egress none: "
delete_sandbox "${sid}" "delete sandbox (egress: none)"

section "Shared volume"
if publish_smoke_volume; then
	run_volume_checks
	# The first attach downloads the volume to the runner. The second usually
	# takes it from the runner's cache, which is how every later attach goes.
	run_volume_checks "second attach: "
	delete_smoke_volume
fi

# A second sandbox: on Firecracker, the snapshot restore path.
section "Second sandbox"
sid2="$(create_sandbox "create second sandbox")"
run_core_guest_checks "${sid2}" "second sandbox: "
delete_sandbox "${sid2}" "delete second sandbox"

section_close
print_summary
if [ "${volumes_skipped}" = "1" ]; then
	printf '%s==> smoke passed (shared volume checks skipped)%s\n' "${color_yellow}" "${color_reset}"
else
	printf '%s==> smoke passed%s\n' "${color_green}" "${color_reset}"
fi
