// Package shellquote provides POSIX shell single-quoting for script fragments.
package shellquote

import "strings"

// Quote wraps text in single quotes for safe embedding in /bin/sh -c scripts.
func Quote(text string) string {
	if text == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(text, "'", `'"'"'`) + "'"
}
