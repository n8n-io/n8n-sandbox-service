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

# --no-renames lists both the old and the new path of a move. -z keeps names
# with a newline, tab or quote as they are. The paths go through a file, because
# a command substitution drops NUL bytes and a process substitution hides the
# exit status of git diff, which must stop the script when it fails.
changed_paths_file=$(mktemp)
trap 'rm -f "$changed_paths_file"' EXIT
git diff -z --no-renames --name-only "$merge_base" "$head" >"$changed_paths_file"

while IFS= read -r -d '' changed_path; do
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
done <"$changed_paths_file"

echo false
