// Command runner-firecracker runs a sandbox runner backed by Firecracker microVMs.
package main

import (
	"github.com/n8n-io/sandbox-service/internal/runner/app"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	firecrackerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee"
)

func main() {
	app.Main("firecracker", runtimeFactory(firecrackerruntime.ResolveConfig))
}

// runtimeFactory returns the function that creates the runtime. resolve is a
// parameter so tests can check what runs before it.
func runtimeFactory(resolve func(*config.Config) (firecrackerruntime.Config, error)) func(*config.Config) (runnerruntime.Runtime, error) {
	return func(cfg *config.Config) (runnerruntime.Runtime, error) {
		firecrackerCfg, err := resolve(cfg)
		if err != nil {
			return nil, err
		}
		return firecrackerruntime.New(cfg, firecrackerCfg), nil
	}
}
