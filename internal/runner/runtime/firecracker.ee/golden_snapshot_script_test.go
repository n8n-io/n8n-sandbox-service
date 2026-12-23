package firecracker

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/n8n-io/sandbox-service/internal/shellquote"
)

// The script runs with its host commands stubbed, and stops when the stub jailer
// opens no API socket.
func TestGoldenSnapshotScriptRunsAsItsOwnUser(t *testing.T) {
	script, err := filepath.Abs("../../../../scripts/firecracker.ee/create-golden-snapshot.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Go's test cache cannot see files read by the bash subprocess.
	if _, err := os.Stat(script); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	callsPath := filepath.Join(dir, "calls")
	quotedCalls := shellquote.Quote(callsPath)
	record := "#!/bin/sh\necho \"${0##*/} $*\" >>" + quotedCalls + "\n"
	stubs := map[string]string{
		// Waits in real time only until the stub jailer, a background job, has run.
		"sleep": "#!/bin/sh\ngrep -q '^jailer ' " + quotedCalls + " || exec /bin/sleep \"$1\"\n",
	}
	for _, name := range []string{"ip", "jailer", "mount", "umount", "install", "chown", "sync"} {
		stubs[name] = record
	}
	for name, content := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	command := exec.CommandContext(t.Context(), "bash", script,
		"--kernel", dir, "--ext4", dir, "--daemon-bin", dir, "--out", dir)
	command.Env = []string{
		"PATH=" + dir + ":/usr/bin:/bin",
		"TMPDIR=" + dir,
		"JAILER_BIN=" + filepath.Join(dir, "jailer"),
		"JAILER_BASE_DIR=" + filepath.Join(dir, "jail"),
		"VOLUME_DRIVES=0",
	}
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "timed out waiting for Firecracker API socket") {
		t.Fatalf("script error = %v, want it to stop at the API socket:\n%s", err, output)
	}

	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.Itoa(goldenSnapshotJailerID)
	if !regexp.MustCompile(`(?m)^jailer .*--uid ` + id + ` --gid ` + id + ` `).Match(calls) {
		t.Errorf("no jailer call with uid and gid %s:\n%s", id, calls)
	}
	for _, want := range []string{
		"ip tuntap add name fc-tap-0 mode tap user " + id + "\n",
		"chown " + id + ":" + id + " ",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("calls missing %q:\n%s", want, calls)
		}
	}
}
