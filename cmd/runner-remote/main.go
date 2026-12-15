// Command runner-remote runs a sandbox runner that creates its sandboxes on a
// platform behind a runtime adapter (docs/remote-runtime.md).
package main

import (
	"github.com/n8n-io/sandbox-service/internal/runner/app"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	remoteruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime/remote"
)

func main() {
	app.Main("remote", func(cfg *config.Config) (runnerruntime.Runtime, error) {
		remoteCfg, err := remoteruntime.LoadConfig()
		if err != nil {
			return nil, err
		}
		return remoteruntime.New(cfg, remoteCfg)
	})
}
