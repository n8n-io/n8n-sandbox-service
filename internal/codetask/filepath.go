// This file holds the task file path format that the API and the code daemon
// share.

package codetask

import (
	"io/fs"
	"strings"
)

const maxFilePathBytes = 1024

// ValidFilePath reports whether path is a valid relative path of a task input
// or output file: slash-separated, with no empty, "." or ".." element.
func ValidFilePath(path string) bool {
	return len(path) <= maxFilePathBytes && path != "." && fs.ValidPath(path) && !strings.ContainsAny(path, "\\\x00")
}
