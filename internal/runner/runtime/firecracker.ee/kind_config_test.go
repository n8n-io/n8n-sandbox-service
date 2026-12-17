package firecracker

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/daemon/volumebuild"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

func TestKindConfigOfCode(t *testing.T) {
	base := testConfig()
	base.CodeDir = "/srv/firecracker/code"
	base.CodeDaemonBin = "/srv/firecracker/bin/code-daemon"
	runnerCfg := &config.Config{CodeMaxMemoryMB: 1024}

	if got := kindConfig(base, runnerCfg, runnerruntime.KindGeneral); got != base {
		t.Fatalf("general kind config = %+v, want the base config", got)
	}
	got := kindConfig(base, runnerCfg, runnerruntime.KindCode)
	if got.TemplateDir != filepath.Join(base.CodeDir, "template") || got.DaemonBin != base.CodeDaemonBin {
		t.Fatalf("code kind template %q, daemon %q", got.TemplateDir, got.DaemonBin)
	}
	if got.SnapshotGuestMemMiB != 1280 || got.SnapshotVolumeDrives != 1 || got.SnapshotInitName != "code-daemon" {
		t.Fatalf("code kind memory %d MiB, drives %d, init %q", got.SnapshotGuestMemMiB, got.SnapshotVolumeDrives, got.SnapshotInitName)
	}

	params := testBootParams(got)
	if err := params.matchesConfig(got); err == nil || !strings.Contains(err.Error(), "mem_size_mib") {
		t.Fatalf("matchesConfig() = %v, want a guest memory mismatch", err)
	}
	params.MemSizeMiB = 1280
	if err := params.matchesConfig(got); err != nil {
		t.Fatalf("matchesConfig() = %v, want none", err)
	}
}

func TestCreateSandboxRefusesAKindItDoesNotServe(t *testing.T) {
	general := testRuntime(1)
	codeOpts := &runnerruntime.CreateOptions{CodeOpts: &runnerruntime.CodeOptions{MemoryMB: 64}}
	if _, err := general.CreateSandbox(context.Background(), "sandbox-000000000001", codeOpts); !errors.Is(err, runnerruntime.ErrCodeSandboxesUnsupported) {
		t.Fatalf("code create on a general runner = %v, want ErrCodeSandboxesUnsupported", err)
	}

	codeOnly := testRuntime(1)
	codeOnly.runnerConfig.SandboxKinds = runnerruntime.Kinds{runnerruntime.KindCode: {}}
	if _, err := codeOnly.CreateSandbox(context.Background(), "sandbox-000000000002", nil); !errors.Is(err, runnerruntime.ErrGeneralSandboxesUnsupported) {
		t.Fatalf("general create on a code runner = %v, want ErrGeneralSandboxesUnsupported", err)
	}
	err := codeOnly.claimVolumeBuild(&volumeBuild{}, volumebuild.Params{}, 0)
	if !errors.Is(err, runnerruntime.ErrCapacityExhausted) {
		t.Fatalf("volume build on a code runner = %v, want ErrCapacityExhausted", err)
	}
}
