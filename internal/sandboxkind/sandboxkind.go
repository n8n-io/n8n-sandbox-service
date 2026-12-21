// Package sandboxkind defines the sandbox kinds that the API and the runner
// share.
package sandboxkind

import (
	"fmt"
	"slices"
	"strings"
)

// Kind says which daemon a sandbox runs.
type Kind string

const (
	// General runs the sandbox daemon.
	General Kind = "general"
	// Code runs the code daemon.
	Code Kind = "code"
)

// All returns every sandbox kind.
func All() []Kind { return []Kind{General, Code} }

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool {
	return k == General || k == Code
}

// Set is a set of sandbox kinds.
type Set map[Kind]struct{}

// Has reports whether kind is in the set.
func (s Set) Has(kind Kind) bool {
	_, ok := s[kind]
	return ok
}

// String returns the kinds in the form Parse reads.
func (s Set) String() string {
	names := make([]string, 0, len(s))
	for kind := range s {
		names = append(names, string(kind))
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// Parse reads a comma-separated list of kinds. The list must name at least
// one kind.
func Parse(text string) (Set, error) {
	kinds := Set{}
	for name := range strings.SplitSeq(text, ",") {
		kind := Kind(strings.TrimSpace(name))
		switch {
		case kind == "":
		case kind.Valid():
			kinds[kind] = struct{}{}
		default:
			return nil, fmt.Errorf("unknown sandbox kind %q: must be %q or %q", kind, General, Code)
		}
	}
	if len(kinds) == 0 {
		return nil, fmt.Errorf("must name at least one sandbox kind")
	}
	return kinds, nil
}
