// Command runner-remote runs a sandbox runner that creates its sandboxes on a
// platform behind a runtime adapter (proto/remoteruntime/v1/remoteruntime.proto).
package main

import (
	"errors"

	"github.com/n8n-io/sandbox-service/internal/runner/app"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	remoteruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime/remote"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

func main() {
	app.Main("remote", func(cfg *config.Config) (runnerruntime.Runtime, error) {
		if cfg.SandboxKinds.Has(sandboxkind.Code) {
			return nil, errors.New("SANDBOX_RUNNER_SANDBOX_KINDS: the remote runner does not support code sandboxes")
		}
		remoteCfg, err := remoteruntime.LoadConfig()
		if err != nil {
			return nil, err
		}
		return remoteruntime.New(cfg, remoteCfg)
	})
}
