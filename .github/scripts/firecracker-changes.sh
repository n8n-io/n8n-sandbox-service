#!/usr/bin/env bash
# Prints "true" when the diff from the merge base of <base> and <head> to <head>
# changes Firecracker code, so the Firecracker e2e lane has to run, else "false".
#
# Usage: firecracker-changes.sh <base> [<head>]   (<head> defaults to HEAD)
#        firecracker-changes.sh --paths <spec-dir>
#
# --paths reads a NUL-delimited list of changed paths from stdin and takes the
# files of <head> from <spec-dir>, so the path rules run without git history.
# It is for test-firecracker-changes.sh.
#
# Firecracker code is:
#   - a path with a directory whose name contains ".ee", or a file name that
#     contains ".ee." (the files LICENSE.md puts under the enterprise license)
#   - e2e/infra/, e2e/lib/ and e2e/run-firecracker*.sh
#   - the Firecracker workflow, this script and its self-test
#   - an added or changed file under e2e/tests/ that contains FIRECRACKER_ONLY
set -euo pipefail

# Set only by --paths.
spec_dir=

# Whether a spec contains FIRECRACKER_ONLY. A deleted file is not in <head>, so
# the search finds nothing.
spec_has_marker() {
	if [[ -n $spec_dir ]]; then
		grep -q -s -F FIRECRACKER_ONLY -- "$spec_dir/$1"
	else
		git grep -q -F FIRECRACKER_ONLY "$head" -- ":(literal)$1"
	fi
}

# Reads NUL-delimited paths from stdin and prints true or false.
classify_paths() {
	local changed_path
	while IFS= read -r -d '' changed_path; do
		case "$changed_path" in
		*.ee*/* | *.ee.* | e2e/infra/* | e2e/lib/* | e2e/run-firecracker*.sh | \
			.github/workflows/e2e-firecracker.yml | .github/scripts/firecracker-changes.sh | \
			.github/scripts/test-firecracker-changes.sh)
			echo true
			return 0
			;;
		e2e/tests/*)
			if spec_has_marker "$changed_path"; then
				echo true
				return 0
			fi
			;;
		esac
	done
	echo false
}

if [[ ${1:-} == --paths ]]; then
	spec_dir=${2:?usage: firecracker-changes.sh --paths <spec-dir>}
	classify_paths
	exit 0
fi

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

classify_paths <"$changed_paths_file"
