// This file defines the sandbox kinds a runner can serve.

package runtime

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrGeneralSandboxesUnsupported is returned when the runner refuses a general
// sandbox because its general kind is disabled. Nothing is created.
var ErrGeneralSandboxesUnsupported = errors.New("runner does not support general sandboxes")

// Kind says which daemon a sandbox runs.
type Kind string

const (
	// KindGeneral runs the sandbox daemon.
	KindGeneral Kind = "general"
	// KindCode runs the code daemon.
	KindCode Kind = "code"
)

// Kind returns the kind of the sandbox the options create.
func (o *CreateOptions) Kind() Kind {
	if o != nil && o.CodeOpts != nil {
		return KindCode
	}
	return KindGeneral
}

// Kinds is a set of sandbox kinds.
type Kinds map[Kind]struct{}

// Has reports whether kind is in the set.
func (k Kinds) Has(kind Kind) bool {
	_, ok := k[kind]
	return ok
}

// String returns the kinds in the form ParseKinds reads.
func (k Kinds) String() string {
	names := make([]string, 0, len(k))
	for kind := range k {
		names = append(names, string(kind))
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// ParseKinds reads a comma-separated list of kinds. The list must name at
// least one kind.
func ParseKinds(text string) (Kinds, error) {
	kinds := Kinds{}
	for name := range strings.SplitSeq(text, ",") {
		kind := Kind(strings.TrimSpace(name))
		switch kind {
		case KindGeneral, KindCode:
			kinds[kind] = struct{}{}
		case "":
		default:
			return nil, fmt.Errorf("unknown sandbox kind %q: must be %q or %q", kind, KindGeneral, KindCode)
		}
	}
	if len(kinds) == 0 {
		return nil, fmt.Errorf("must name at least one sandbox kind")
	}
	return kinds, nil
}
