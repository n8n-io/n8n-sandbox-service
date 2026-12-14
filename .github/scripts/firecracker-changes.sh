#!/usr/bin/env bash
# Prints "true" when the diff from the merge base of <base> and <head> to <head>
# changes Firecracker code, so the Firecracker e2e lane has to run, else "false".
#
# Usage: firecracker-changes.sh <base> [<head>]   (<head> defaults to HEAD)
#
# Firecracker code is:
#   - a path with a directory whose name contains ".ee", or a file name that
#     contains ".ee." (the files LICENSE.md puts under the enterprise license)
#   - e2e/infra/, e2e/lib/ and e2e/run-firecracker*.sh
#   - the Firecracker workflow and this script
#   - an added or changed file under e2e/tests/ that contains FIRECRACKER_ONLY
set -euo pipefail

base=${1:?usage: firecracker-changes.sh <base> [<head>]}
head=${2:-HEAD}

merge_base=$(git merge-base "$base" "$head")

# --no-renames lists both the old and the new path of a move. A failing git
# diff must stop the script, so it runs outside the loop's input redirect.
changed_paths=$(git -c core.quotepath=off diff --no-renames --name-only "$merge_base" "$head")

while IFS= read -r changed_path; do
	case "$changed_path" in
	*.ee*/* | *.ee.* | e2e/infra/* | e2e/lib/* | e2e/run-firecracker*.sh | \
		.github/workflows/e2e-firecracker.yml | .github/scripts/firecracker-changes.sh)
		echo true
		exit 0
		;;
	e2e/tests/*)
		# A deleted file is not in <head>, so grep finds nothing.
		if git grep -q -F FIRECRACKER_ONLY "$head" -- ":(literal)$changed_path"; then
			echo true
			exit 0
		fi
		;;
	esac
done <<<"$changed_paths"

echo false
