// Code sandboxes: the sandbox profile of containers that run the code daemon
// from the code image.
package docker

import (
	"context"
	"errors"
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
)

// codeProfile is the sandbox profile of code sandboxes.
type codeProfile struct {
	config     Config
	cpuPercent int
	// waitForCodeDaemon is a field so that tests can replace it.
	waitForCodeDaemon func(ctx context.Context, baseURL string) error
}

var _ sandboxProfile = (*codeProfile)(nil)

// checkCodeConfig refuses a runner that enables code sandboxes without a
// code image.
func checkCodeConfig(runnerConfig *config.Config, cfg Config) error {
	if runnerConfig.CodeSandboxesEnabled && cfg.CodeImage == "" {
		return errors.New("SANDBOX_RUNNER_DOCKER_CODE_IMAGE must be set when SANDBOX_RUNNER_CODE_SANDBOXES_ENABLED is true")
	}
	return nil
}

func newCodeProfile(runnerConfig *config.Config, cfg Config) *codeProfile {
	return &codeProfile{
		config:            cfg,
		cpuPercent:        runnerConfig.CodeCPUPercent,
		waitForCodeDaemon: waitForCodeDaemon,
	}
}

func (p *codeProfile) kind() sandboxKind { return sandboxKindCode }

func (p *codeProfile) image() string { return p.config.CodeImage }

// limits keeps the default pids and disk limits. The code options set the
// memory, and the runner sets the CPU.
func (p *codeProfile) limits(opts *CreateOptions) *ResourceLimits {
	limits := defaultLimits(p.config)
	limits.MemoryMB = opts.CodeOpts.MemoryMB
	limits.CPUPercent = p.cpuPercent
	return limits
}

func (p *codeProfile) waitReady(ctx context.Context, baseURL string) error {
	return p.waitForCodeDaemon(ctx, baseURL)
}

// waitForCodeDaemon waits for the code daemon's /healthz only. The code daemon
// starts its runtime on the first task, and has no /executions route.
func waitForCodeDaemon(ctx context.Context, baseURL string) error {
	return pollDaemon(ctx, baseURL, func(*http.Client) (bool, error) { return true, nil })
}
