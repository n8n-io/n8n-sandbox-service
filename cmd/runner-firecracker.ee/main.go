// Command runner-firecracker runs a sandbox runner backed by Firecracker microVMs.
package main

import (
	"errors"

	"github.com/n8n-io/sandbox-service/internal/runner/app"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	firecrackerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee"
)

func main() {
	app.Main("firecracker", func(cfg *config.Config) (runnerruntime.Runtime, error) {
		if cfg.SandboxKinds.Has(runnerruntime.KindCode) {
			return nil, errors.New("SANDBOX_RUNNER_SANDBOX_KINDS: the firecracker runner does not support code sandboxes")
		}
		firecrackerCfg, err := firecrackerruntime.ResolveConfig(cfg)
		if err != nil {
			return nil, err
		}
		return firecrackerruntime.New(cfg, firecrackerCfg), nil
	})
}
