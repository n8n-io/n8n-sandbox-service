package firecracker

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestSandboxFilesFollowTheUserOfTheSlot(t *testing.T) {
	rt := testRuntimeT(t, 2)
	stubCreateDeps(rt)
	var jailScript, cleanupScript, jailerUser string
	rt.deps.run = func(_ context.Context, _ string, args ...string) error {
		switch script := args[len(args)-1]; {
		case strings.Contains(script, "mount --bind"):
			jailScript = script
		case strings.Contains(script, "umount -l"):
			cleanupScript = script
		}
		return nil
	}
	rt.deps.start = func(_ context.Context, _ func(error), _ string, args ...string) (process, error) {
		jailerUser = argAfter(args, "--uid") + ":" + argAfter(args, "--gid")
		return &fakeProcess{}, nil
	}
	wantOnSandboxFiles := func(script, command string) {
		t.Helper()
		_, files, _ := strings.Cut(script, command+" ")
		files, _, _ = strings.Cut(files, "\n")
		for _, file := range []string{"rootfs.ext4", "snapshot_mem", "snapshot_state"} {
			if !strings.Contains(files, file) {
				t.Errorf("no %s of %s:\n%s", command, file, script)
			}
		}
	}

	const firstID, secondID = "sandbox-id-first1234", "sandbox-id-second123"
	for slot, sandboxID := range []string{firstID, secondID} {
		if _, err := rt.CreateSandbox(context.Background(), sandboxID, nil); err != nil {
			t.Fatalf("CreateSandbox(%s) failed: %v", sandboxID, err)
		}
		user := strconv.Itoa(firstSlotJailerID + slot)
		if want := user + ":" + user; jailerUser != want {
			t.Errorf("jailer runs as %s, want %s", jailerUser, want)
		}
		wantOnSandboxFiles(jailScript, "chown "+user+":"+user)
		wantOnSandboxFiles(jailScript, "chmod 0600")
		jailDir := filepath.Join(rt.config.JailerBaseDir, "firecracker", "sandbox-"+shortID(sandboxID))
		if !strings.Contains(jailScript, "chmod 0700 '"+jailDir+"'\n") {
			t.Errorf("no chmod 0700 of the jail directory:\n%s", jailScript)
		}
	}

	if err := rt.StopSandbox(context.Background(), firstID); err != nil {
		t.Fatalf("StopSandbox() failed: %v", err)
	}
	wantOnSandboxFiles(cleanupScript, "chown root:root")
}
