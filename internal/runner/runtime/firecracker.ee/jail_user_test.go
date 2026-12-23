package firecracker

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	fcnetwork "github.com/n8n-io/sandbox-service/internal/runner/runtime/firecracker.ee/network"
)

// The uid and gid follow the slot: a sandbox that wakes on another slot gets
// that slot's user, and one that gives up its slot gives up its files too.
func TestSandboxFilesFollowTheUserOfTheSlot(t *testing.T) {
	rt := testRuntimeT(t, 2)
	stubCreateDeps(rt)
	var scripts []string
	rt.deps.run = func(_ context.Context, _ string, args ...string) error {
		scripts = append(scripts, args[len(args)-1])
		return nil
	}
	var jailerIDs []string
	rt.deps.start = func(_ context.Context, _ func(error), _ string, args ...string) (process, error) {
		jailerIDs = append(jailerIDs, argAfter(args, "--uid")+":"+argAfter(args, "--gid"))
		return &fakeProcess{}, nil
	}

	const firstID, secondID = "sandbox-id-first1234", "sandbox-id-second123"
	files := func(sandboxID string) string {
		dir := sandboxDataDir(rt.runnerConfig.DataDir, sandboxID)
		return "'" + filepath.Join(dir, "rootfs.ext4") + "' '" + filepath.Join(dir, "snapshot_mem") + "' '" + filepath.Join(dir, "snapshot_state") + "'"
	}
	jailDir := func(sandboxID string) string {
		return filepath.Join(rt.config.JailerBaseDir, "firecracker", "sandbox-"+shortID(sandboxID))
	}
	// wantJail checks the last activation of a sandbox against the slot it got.
	wantJail := func(sandboxID string, id int) {
		t.Helper()
		user := strconv.Itoa(id)
		if got, want := jailerIDs[len(jailerIDs)-1], user+":"+user; got != want {
			t.Errorf("jailer runs as %s, want %s", got, want)
		}
		if script := lastScriptWith(scripts, "tuntap"); !strings.Contains(script, "mode tap user '"+user+"'\n") {
			t.Errorf("the tap is not owned by %s:\n%s", user, script)
		}
		script := lastScriptWith(scripts, "mount --bind", jailDir(sandboxID))
		inJail := func(name string) string { return "'" + filepath.Join(jailDir(sandboxID), "root") + "'/" + name }
		// The rootfs is named by its drive path, so it is quoted as a whole.
		handedOver := inJail("snapshot_mem") + " " + inJail("snapshot_state") + " '" + filepath.Join(jailDir(sandboxID), "root", "rootfs.ext4") + "'\n"
		for _, want := range []string{
			"chmod 0700 '" + jailDir(sandboxID) + "'\n",
			"chmod 0600 " + handedOver,
			"chown " + user + ":" + user + " " + handedOver,
		} {
			if !strings.Contains(script, want) {
				t.Errorf("the jail script lacks %q:\n%s", want, script)
			}
		}
	}

	for index, sandboxID := range []string{firstID, secondID} {
		if _, err := rt.CreateSandbox(context.Background(), sandboxID, nil); err != nil {
			t.Fatalf("CreateSandbox(%s) failed: %v", sandboxID, err)
		}
		wantJail(sandboxID, firstSlotJailerID+index)
	}

	if err := rt.StopSandbox(context.Background(), firstID); err != nil {
		t.Fatalf("StopSandbox() failed: %v", err)
	}
	cleanup := lastScriptWith(scripts, "umount -l", jailDir(firstID))
	if want := "chown root:root " + files(firstID); !strings.Contains(cleanup, want) {
		t.Errorf("the stop keeps the files on the slot's user:\nwant %s\ngot\n%s", want, cleanup)
	}

	// A third sandbox takes slot 0, so the first wakes on slot 1.
	if _, err := rt.CreateSandbox(context.Background(), "sandbox-id-third1234", nil); err != nil {
		t.Fatalf("CreateSandbox() failed: %v", err)
	}
	if err := rt.DeleteSandbox(context.Background(), secondID); err != nil {
		t.Fatalf("DeleteSandbox() failed: %v", err)
	}
	// Deleting the second sandbox unwired slot 1, so the wake builds it again.
	if _, err := rt.EnsureSandboxRunning(context.Background(), firstID); err != nil {
		t.Fatalf("EnsureSandboxRunning() failed: %v", err)
	}
	wantJail(firstID, firstSlotJailerID+1)
}

// lastScriptWith returns the last script that holds every text, or "".
func lastScriptWith(scripts []string, texts ...string) string {
	for _, script := range slices.Backward(scripts) {
		if !slices.ContainsFunc(texts, func(text string) bool { return !strings.Contains(script, text) }) {
			return script
		}
	}
	return ""
}

// The reserved ids are no slot's, and every id stays clear of the host's
// accounts and of the /etc/subuid ranges.
func TestJailerIDsStayInTheirRange(t *testing.T) {
	lastSlotID := slotJailerID(fcnetwork.MaxSlots - 1)
	if goldenSnapshotJailerID <= 65535 || lastSlotID >= 100000 {
		t.Errorf("ids %d to %d leave 65536 to 99999", goldenSnapshotJailerID, lastSlotID)
	}
	if goldenSnapshotJailerID == volumeBuildJailerID || max(goldenSnapshotJailerID, volumeBuildJailerID) >= firstSlotJailerID {
		t.Errorf("the ids of the golden snapshot (%d) and the volume build (%d) are not below the slots' (%d)",
			goldenSnapshotJailerID, volumeBuildJailerID, firstSlotJailerID)
	}
}
