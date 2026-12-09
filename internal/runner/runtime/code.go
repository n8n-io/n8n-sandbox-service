// This file defines the create options of a code sandbox.

package runtime

import (
	"errors"
	"fmt"

	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/volume"
)

// ErrCodeSandboxesUnsupported is returned when CreateSandbox refuses a code
// sandbox: the runner has code sandboxes disabled, or its runtime cannot
// start them. Nothing is created.
var ErrCodeSandboxesUnsupported = errors.New("runner does not support code sandboxes")

// CodeOptions makes a sandbox a code sandbox: it starts from the code image
// and runs the code daemon.
type CodeOptions struct {
	MemoryMB int64 `json:"memory_mb"`
}

func validateCodeSandboxOptions(options *CodeOptions, egress Egress, volumes Volumes) error {
	if options == nil {
		return nil
	}
	if options.MemoryMB < codetask.MinSandboxMemoryMB {
		return fmt.Errorf("code_options: memory_mb must be at least %d", codetask.MinSandboxMemoryMB)
	}
	if egress != EgressNone {
		return errors.New("code_options: a code sandbox must have egress none")
	}
	return validateCodeSandboxVolumes(volumes)
}

func validateCodeSandboxVolumes(volumes Volumes) error {
	if len(volumes) == 0 {
		return nil
	}
	if len(volumes) > 1 || !isCodeRuntimeVolume(volumes[0]) {
		return fmt.Errorf("code_options: a code sandbox can have only its runtime volume, required and shared, at %s", codetask.RuntimeMountPath)
	}
	return nil
}

func isCodeRuntimeVolume(vol Volume) bool {
	return vol.Scope == volume.SharedScope && vol.MountPath == codetask.RuntimeMountPath && !vol.Optional
}
