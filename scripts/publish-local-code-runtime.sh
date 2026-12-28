#!/bin/sh
# Publishes the e2e code runtime volume to the local Compose API, so that
# `make up` can create code sandboxes. Runs in the code-runtime-publish service.
#
# Environment:
#   SANDBOX_API_BASE  — API base URL
#   SANDBOX_API_KEY   — admin X-Api-Key
#   RUNTIME_TAR       — path of the runtime volume tar
#   RUNTIME_NAME      — name of the volume (see docs/code-runtime-volume.md)
set -eu

digest="sha256:$(sha256sum "${RUNTIME_TAR}" | cut -d' ' -f1)"

# A name has one volume. An API that kept its data can hold an older build
# under the name.
volumes=$(curl -fsS -H "X-Api-Key: ${SANDBOX_API_KEY}" \
	"${SANDBOX_API_BASE}/shared-volumes?name=${RUNTIME_NAME}")
# The API writes the volume digest before the optional image digest.
existing=$(printf '%s' "${volumes}" | grep -o 'sha256:[0-9a-f]\{64\}' | head -n 1)
if [ -n "${existing}" ] && [ "${existing}" != "${digest}" ]; then
	echo "Deleting ${RUNTIME_NAME} ${existing} ..."
	status=$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE -H "X-Api-Key: ${SANDBOX_API_KEY}" \
		"${SANDBOX_API_BASE}/shared-volumes/${existing}")
	# The old volume can disappear after the lookup.
	case "${status}" in
	204 | 404) ;;
	*)
		echo "Failed to delete ${existing}: HTTP ${status}" >&2
		exit 1
		;;
	esac
fi

echo "Publishing ${RUNTIME_NAME} ${digest} ..."
curl -fsS -o /dev/null -T "${RUNTIME_TAR}" -H "X-Api-Key: ${SANDBOX_API_KEY}" \
	"${SANDBOX_API_BASE}/shared-volumes/${digest}?name=${RUNTIME_NAME}"
echo "Published ${RUNTIME_NAME}."
