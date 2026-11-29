// Sandbox profiles: what differs between the kinds of sandbox the runtime
// creates. The runtime picks a profile once per sandbox and asks it for the rest.
package docker

import (
	"context"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// sandboxKind says which daemon a sandbox container runs.
type sandboxKind string

const (
	// sandboxKindGeneral runs the sandbox daemon from the sandbox image.
	sandboxKindGeneral sandboxKind = "general"
	// sandboxKindCode runs the code daemon from the code image.
	sandboxKindCode sandboxKind = "code"
)

// sandboxProfile is one kind of sandbox: its image, its limits and how to
// know that its daemon is ready.
type sandboxProfile interface {
	kind() sandboxKind
	image() string
	limits(opts *CreateOptions) *ResourceLimits
	waitReady(ctx context.Context, baseURL string) error
}

// profileFor returns the profile of a sandbox to create.
func (m *Runtime) profileFor(opts *CreateOptions) (sandboxProfile, error) {
	if opts == nil || opts.CodeOpts == nil {
		return m.general, nil
	}
	if m.code == nil {
		return nil, runnerruntime.ErrCodeSandboxesUnsupported
	}
	return m.code, nil
}

// profileOf returns the profile of a container from its kind label. A
// container without the label is general. A code container can only exist
// when the runner has a code profile: New removes every managed container.
func (m *Runtime) profileOf(inspect *containerInspect) sandboxProfile {
	if sandboxKind(inspect.Config.Labels[containerLabelKind]) == sandboxKindCode && m.code != nil {
		return m.code
	}
	return m.general
}
