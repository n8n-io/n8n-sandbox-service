#!/usr/bin/env bash
# CI self-test for the path rules of firecracker-changes.sh. It runs the script
# in --paths mode, so it needs neither git history nor a commit.
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/firecracker-changes.sh"
spec_dir="$(mktemp -d)"
trap 'rm -rf "$spec_dir"' EXIT

failures=0

write_spec() {
	mkdir -p "$spec_dir/$(dirname "$1")"
	printf '%s\n' "$2" >"$spec_dir/$1"
}

# Runs one case: expect <want> <name> [<changed path>...]
expect() {
	local want=$1 name=$2 got status=0
	shift 2
	# printf with no argument would print one empty path.
	got=$({ [[ $# -eq 0 ]] || printf '%s\0' "$@"; } | bash "$script" --paths "$spec_dir") || status=$?
	if [[ $status -ne 0 ]]; then
		got="exit status $status"
	fi
	if [[ $got == "$want" ]]; then
		echo "ok   $name"
	else
		echo "FAIL $name: want $want, got $got" >&2
		failures=$((failures + 1))
	fi
}

write_spec e2e/tests/marked.spec.ts 'test.describe("x", { tag: "FIRECRACKER_ONLY" }, () => {})'
write_spec e2e/tests/plain.spec.ts 'test("x", () => {})'
write_spec e2e/tests/near-miss.spec.ts 'FIRECRACKER_ON firecracker_only'
write_spec e2e/other/marked.spec.ts 'FIRECRACKER_ONLY'
write_spec $'e2e/tests/tab\there "quote"\nline.spec.ts' 'FIRECRACKER_ONLY'
write_spec $'e2e/tests/tab\tplain "quote"\nline.spec.ts' 'plain'

expect false "empty list"
expect true "directory with .ee in its name" scripts/firecracker.ee/build.sh
expect true "directory named .ee" a/.ee/c.go
expect true "directory named .ee at the root" .ee/c.go
expect true "nested under a directory with .ee in its name" a/b.ee/c/d.go
expect false "directory name without .ee" scripts/firecracker.e/build.sh
expect false "directory name that ends in ee" scripts/ee/build.sh
expect true "file with .ee. in its name" internal/runner.ee.go
expect false "file name that ends in .ee" internal/runner.ee
expect false "file name with .ee- in it" docs/notes.ee-draft.md
expect true "e2e/infra/" e2e/infra/main.tf
expect false "e2e/infrastructure/" e2e/infrastructure/main.tf
expect true "e2e/lib/" e2e/lib/helper.sh
expect false "e2e/library/" e2e/library/helper.sh
expect false "e2e/lib under another directory" src/e2e/lib/helper.sh
expect true "e2e/run-firecracker.sh" e2e/run-firecracker.sh
expect true "e2e/run-firecracker-lane.sh" e2e/run-firecracker-lane.sh
expect false "e2e/run-docker.sh" e2e/run-docker.sh
expect false "e2e/run-firecracker.md" e2e/run-firecracker.md
expect true "the Firecracker workflow" .github/workflows/e2e-firecracker.yml
expect false "another workflow" .github/workflows/e2e.yml
expect true "the detection script" .github/scripts/firecracker-changes.sh
expect true "the self-test" .github/scripts/test-firecracker-changes.sh
expect false "another script" .github/scripts/prune-dev-images.sh
expect true "spec with the marker" e2e/tests/marked.spec.ts
expect false "spec without the marker" e2e/tests/plain.spec.ts
expect false "spec with a near miss of the marker" e2e/tests/near-miss.spec.ts
expect false "deleted spec" e2e/tests/deleted.spec.ts
expect false "marker outside e2e/tests/" e2e/other/marked.spec.ts
expect true "spec with a tab, quote and newline and the marker" $'e2e/tests/tab\there "quote"\nline.spec.ts'
expect false "spec with a tab, quote and newline without the marker" $'e2e/tests/tab\tplain "quote"\nline.spec.ts'
expect true "name with a tab, quote and newline under a .ee directory" $'docs/tab\t"quote"\n.ee/file'
expect false "name with a tab, quote and newline that matches no rule" $'docs/tab\t"quote"\nline.md'
expect false "glob characters do not match a spec" 'e2e/tests/*.spec.ts'
expect true "the marker in the last of several paths" README.md e2e/tests/plain.spec.ts e2e/tests/marked.spec.ts
expect false "several paths that match no rule" README.md e2e/tests/plain.spec.ts e2e/tests/deleted.spec.ts

if [[ $failures -ne 0 ]]; then
	echo "$failures case(s) failed" >&2
	exit 1
fi
