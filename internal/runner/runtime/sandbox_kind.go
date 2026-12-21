// This file ties the sandbox kinds to the runtime create options.

package runtime

import (
	"errors"

	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// ErrGeneralSandboxesUnsupported is returned when the runner refuses a general
// sandbox because its general kind is disabled. Nothing is created.
var ErrGeneralSandboxesUnsupported = errors.New("runner does not support general sandboxes")

// Kind returns the kind of the sandbox the options create.
func (o *CreateOptions) Kind() sandboxkind.Kind {
	if o != nil && o.CodeOpts != nil {
		return sandboxkind.Code
	}
	return sandboxkind.General
}
