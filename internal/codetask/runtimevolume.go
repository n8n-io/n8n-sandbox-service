// This file holds the runtime volume contract of docs/code-runtime-volume.md.

package codetask

import "strings"

// RuntimeMountPath is the mount path defined in docs/code-runtime-volume.md.
const RuntimeMountPath = "/mnt/code-runtime"

// RuntimeVolumeName returns the name of the shared volume that holds runtime
// at version, as defined in docs/code-runtime-volume.md.
func RuntimeVolumeName(runtime, version string) string {
	return "code-runtime-" + runtime + "-" + strings.ReplaceAll(strings.ToLower(version), "+", "_")
}
