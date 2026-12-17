// Derive the template, golden snapshot and daemon config of each sandbox kind a
// runner serves.

package firecracker

import (
	"path/filepath"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

const (
	// A code guest has one vCPU, so its CPU limit is one core.
	codeGuestCPUPercent = 100
	// codeGuestOverheadMiB is guest RAM on top of the largest memory a code
	// sandbox can ask for: the kernel, the code daemon and the page cache.
	codeGuestOverheadMiB = 256
	// A code guest has one volume drive, for its runtime volume.
	codeVolumeDrives = 1
)

// servedKinds returns the sandbox kinds the runner serves.
func servedKinds(runnerCfg *config.Config) []runnerruntime.Kind {
	var served []runnerruntime.Kind
	for _, kind := range []runnerruntime.Kind{runnerruntime.KindGeneral, runnerruntime.KindCode} {
		if runnerCfg.SandboxKinds.Has(kind) {
			served = append(served, kind)
		}
	}
	return served
}

// kindConfig returns base with the template, snapshot and daemon of a kind.
func kindConfig(base Config, runnerCfg *config.Config, kind runnerruntime.Kind) Config {
	if kind != runnerruntime.KindCode {
		return base
	}
	cfg := base
	cfg.TemplateDir = filepath.Join(base.CodeDir, "template")
	cfg.SnapshotMemPath = filepath.Join(base.CodeDir, "snapshots", "mem")
	cfg.SnapshotStatePath = filepath.Join(base.CodeDir, "snapshots", "state")
	cfg.DaemonBin = base.CodeDaemonBin
	cfg.SnapshotGuestMemMiB = runnerCfg.CodeMaxMemoryMB + codeGuestOverheadMiB
	cfg.SnapshotVolumeDrives = codeVolumeDrives
	cfg.SnapshotInitName = "code-daemon"
	return cfg
}

// kindConfig returns the config of the template and golden snapshot a kind of
// sandbox is created from.
func (r *Runtime) kindConfig(kind runnerruntime.Kind) Config {
	return kindConfig(r.config, r.runnerConfig, kind)
}

func (r *Runtime) servedKinds() []runnerruntime.Kind {
	return servedKinds(r.runnerConfig)
}
