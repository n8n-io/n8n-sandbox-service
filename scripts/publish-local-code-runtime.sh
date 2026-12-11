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
existing=$(curl -fsS -H "X-Api-Key: ${SANDBOX_API_KEY}" \
	"${SANDBOX_API_BASE}/shared-volumes?name=${RUNTIME_NAME}" |
	grep -o 'sha256:[0-9a-f]\{64\}' || true)
for other in ${existing}; do
	if [ "${other}" != "${digest}" ]; then
		echo "Deleting ${RUNTIME_NAME} ${other} ..."
		curl -fsS -X DELETE -H "X-Api-Key: ${SANDBOX_API_KEY}" \
			"${SANDBOX_API_BASE}/shared-volumes/${other}"
	fi
done

echo "Publishing ${RUNTIME_NAME} ${digest} ..."
curl -fsS -o /dev/null -T "${RUNTIME_TAR}" -H "X-Api-Key: ${SANDBOX_API_KEY}" \
	"${SANDBOX_API_BASE}/shared-volumes/${digest}?name=${RUNTIME_NAME}"
echo "Published ${RUNTIME_NAME}."
