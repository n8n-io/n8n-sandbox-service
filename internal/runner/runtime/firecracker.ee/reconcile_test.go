package firecracker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/shellquote"
)

func TestStartupNetworkCleanupScript(t *testing.T) {
	script := startupNetworkCleanupScript()
	if !strings.Contains(script, "grep '^fc-sb-' | xargs -r -n1 ip netns delete") {
		t.Fatalf("script = %q, want slot netns cleanup", script)
	}
	if !strings.Contains(script, "grep '^fc-veth-' | xargs -r -n1 ip link delete") {
		t.Fatalf("script = %q, want host veth cleanup", script)
	}
}

// Runs the two scripts that delete microVM namespaces at startup, with their host
// commands stubbed. A microVM left running has to be killed while its namespace
// still has a name, or it keeps an id that a new one gets.
func TestStartupKillsLeftoverMicroVMsBeforeDeletingTheirNamespaces(t *testing.T) {
	dir := t.TempDir()
	callsPath := filepath.Join(dir, "calls")
	record := "#!/bin/sh\necho \"${0##*/} $*\" >>" + shellquote.Quote(callsPath) + "\n"
	// The pids are above any the kernel gives out, so a kill that misses the stub
	// finds nothing.
	stubs := map[string]string{
		"ip": record + `case "$*" in
"netns list") printf 'fc-sb-0 (id: 0)\nfc-sb-1\nunrelated\n' ;;
"netns pids fc-sb-0") echo 99999901 ;;
"netns pids fc-volume-build") echo 99999902 ;;
esac
`,
		"kill":   record,
		"umount": record,
	}
	for name, content := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rt := testRuntimeT(t, 1)
	rt.config.JailerBaseDir = dir

	for _, script := range []string{volumeBuildCleanupScript(rt.volumeBuildFiles()), startupNetworkCleanupScript()} {
		command := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
		command.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("script failed: %v\n%s\n%s", err, output, script)
		}
	}

	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range []struct{ kill, delete string }{
		{"kill -KILL 99999901\n", "ip netns delete fc-sb-0\n"},
		{"kill -KILL 99999902\n", "ip netns delete fc-volume-build\n"},
	} {
		killedAt, deletedAt := strings.Index(string(calls), order.kill), strings.Index(string(calls), order.delete)
		if killedAt < 0 || deletedAt < killedAt {
			t.Errorf("want %q before %q, got calls:\n%s", order.kill, order.delete, calls)
		}
	}
	if strings.Contains(string(calls), "pids unrelated") {
		t.Errorf("a namespace that is not the runner's was searched:\n%s", calls)
	}
}

func TestReconcileSandboxDataDirsRemovesEntries(t *testing.T) {
	dataDir := t.TempDir()
	sandboxDir := filepath.Join(dataDir, "sandbox-id-1234567890")
	if err := os.MkdirAll(filepath.Join(sandboxDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandboxDir, "rootfs.ext4"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	rt := newTestRuntime(1)
	rt.runnerConfig.DataDir = dataDir

	if err := rt.reconcileSandboxDataDirs(context.Background()); err != nil {
		t.Fatalf("reconcileSandboxDataDirs() failed: %v", err)
	}
	if _, err := os.Stat(sandboxDir); !os.IsNotExist(err) {
		t.Fatalf("sandbox dir still exists: %v", err)
	}
}

// A missing data dir is reported, not created: it may be the mount point of a
// volume that is not mounted, and creating it would put sandboxes on the
// filesystem underneath.
func TestReconcileSandboxDataDirsReportsMissingDir(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "sandboxes")
	rt := newTestRuntime(1)
	rt.runnerConfig.DataDir = dataDir

	if err := rt.reconcileSandboxDataDirs(context.Background()); err == nil || !strings.Contains(err.Error(), dataDir) {
		t.Fatalf("reconcileSandboxDataDirs() error = %v, want the missing data dir named", err)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("data dir after reconcile: stat error = %v, want it still missing", err)
	}
}

func TestReconcileJailerStateRunsCleanupScript(t *testing.T) {
	var gotScript string
	rt := newTestRuntime(1)
	rt.deps.pathExists = func(path string) bool { return path == "/srv/jailer/firecracker" }
	rt.deps.run = func(_ context.Context, name string, args ...string) error {
		if name != "sudo" || len(args) < 3 || args[0] != "/bin/sh" || args[1] != "-c" {
			t.Fatalf("unexpected command %s %v", name, args)
		}
		gotScript = args[2]
		return nil
	}

	if err := rt.reconcileJailerState(context.Background()); err != nil {
		t.Fatalf("reconcileJailerState() failed: %v", err)
	}
	if !strings.Contains(gotScript, "rm -rf") || !strings.Contains(gotScript, "/srv/jailer/firecracker") {
		t.Fatalf("script = %q, want jailer rm -rf", gotScript)
	}
}

func TestReconcileOnStartupRemovesOrphanSandboxDirs(t *testing.T) {
	dataDir := t.TempDir()
	leftover := filepath.Join(dataDir, "orphan-sandbox-id")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}

	rt := newTestRuntime(4)
	rt.runnerConfig.DataDir = dataDir
	var killedBeforeTheFiles bool
	rt.deps.run = func(_ context.Context, name string, args ...string) error {
		if len(args) >= 3 && args[1] == "-c" && strings.Contains(args[2], "grep '^fc-sb-'") {
			_, err := os.Stat(leftover)
			killedBeforeTheFiles = err == nil
		}
		return nil
	}
	rt.deps.pathExists = func(string) bool { return false }

	rt.reconcileOnStartup(context.Background())

	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("orphan sandbox dir still exists after reconcile: %v", err)
	}
	if !killedBeforeTheFiles {
		t.Fatal("want the slot network cleanup, which kills leftover microVMs, to run before files are removed")
	}
}

func TestSnapshotBuildReapScriptKillsTheVMBeforeRemovingItsJail(t *testing.T) {
	script := snapshotBuildReapScript("/srv/jailer's base")
	kill := strings.Index(script, "grep '^fc-snapshot-'")
	pids := strings.Index(script, "ip netns pids \"$name\" | xargs -r kill -KILL")
	unmount := strings.Index(script, "xargs -0 -r -n1 umount -l")
	remove := strings.Index(script, "rm -rf \"$jail\"")
	if kill < 0 || pids < kill || unmount < pids || remove < unmount {
		t.Fatalf("script = %q, want the snapshot netns killed, then its binds unmounted, then the jail removed", script)
	}
	// find ignores the result of -exec ... {} \;, so only {} + lets a failed rm
	// fail the script.
	if strings.Contains(script, "while ") || !strings.Contains(script, "' sh {} +") {
		t.Fatalf("script = %q, want find -exec ... {} + so a failed rm fails the script", script)
	}
	// GNU find refuses {} + when {} appears anywhere else in its arguments.
	if placeholderCount := strings.Count(script, "{}"); placeholderCount != 1 {
		t.Fatalf("script = %q has %d {}, want exactly one for GNU find -exec ... {} +", script, placeholderCount)
	}
	if strings.Contains(script, "fc-sb-") {
		t.Fatalf("script = %q, want only snapshot-builder netns", script)
	}
	if !strings.Contains(script, "'/srv/jailer'\"'\"'s base/firecracker'") || strings.Contains(script, "/srv/jailer's base") {
		t.Fatalf("script = %q, want the jailer path quoted", script)
	}
	if !strings.Contains(script, "-name 'snapshot-*'") {
		t.Fatalf("script = %q, want only snapshot-* jails removed", script)
	}
	if err := exec.Command("/bin/sh", "-n", "-c", script).Run(); err != nil {
		t.Fatalf("script does not parse: %v\n%s", err, script)
	}
	innerStart := strings.Index(script, "sh -c '")
	innerEnd := strings.LastIndex(script, "' sh")
	if innerStart < 0 || innerEnd < innerStart {
		t.Fatalf("script = %q, want an inner sh -c", script)
	}
	inner := script[innerStart+len("sh -c '") : innerEnd]
	if err := exec.Command("/bin/sh", "-n", "-c", inner).Run(); err != nil {
		t.Fatalf("inner script does not parse: %v\n%s", err, inner)
	}
}
