// Tests that the seed script of the pod copies the home directory only once.

package kube

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runSeedScript runs seedScript with the image home and the state volume in a
// temporary directory instead of /home/user and /state.
func runSeedScript(t *testing.T, imageHome, stateVolume string) {
	t.Helper()
	script := strings.NewReplacer("/home/user", imageHome, "/state", stateVolume).Replace(seedScript)
	if output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("seed script: %v\n%s", err, output)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestSeedScriptCopiesTheHomeDirectoryOnlyOnce(t *testing.T) {
	root := t.TempDir()
	imageHome, stateVolume := filepath.Join(root, "image-home"), filepath.Join(root, "state")
	for _, directory := range []string{imageHome, stateVolume} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(imageHome, ".profile"), []byte("from the image"), 0o644); err != nil {
		t.Fatal(err)
	}
	// What an earlier start that was killed half way leaves behind.
	if err := os.MkdirAll(filepath.Join(stateVolume, "home.tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateVolume, "home.tmp", "partial"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	runSeedScript(t, imageHome, stateVolume)
	stateHome := filepath.Join(stateVolume, "home")
	if got := readFile(t, filepath.Join(stateHome, ".profile")); got != "from the image" {
		t.Errorf("first start: .profile = %q", got)
	}
	for _, leftover := range []string{filepath.Join(stateVolume, "home.tmp"), filepath.Join(stateHome, "partial")} {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Errorf("%s exists after the first start (err = %v)", leftover, err)
		}
	}
	for _, directory := range []string{"work", "tmp"} {
		info, err := os.Stat(filepath.Join(stateVolume, directory))
		if err != nil || info.Mode()&os.ModeSticky == 0 || info.Mode().Perm() != 0o777 {
			t.Errorf("%s: info = %v, err = %v, want a sticky 1777 directory", directory, info, err)
		}
	}

	// The user changes the home directory, and a new image has another one.
	if err := os.WriteFile(filepath.Join(stateHome, ".profile"), []byte("edited by the user"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateHome, "mine"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imageHome, ".profile"), []byte("from a newer image"), 0o644); err != nil {
		t.Fatal(err)
	}
	runSeedScript(t, imageHome, stateVolume)
	if got := readFile(t, filepath.Join(stateHome, ".profile")); got != "edited by the user" {
		t.Errorf("later start: .profile = %q, want the file of the user", got)
	}
	if got := readFile(t, filepath.Join(stateHome, "mine")); got != "kept" {
		t.Errorf("later start: mine = %q", got)
	}
	// A second copy would end up inside the first, because mv moves a directory into one that exists.
	entries, err := os.ReadDir(stateHome)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{".profile", "mine"}; !slices.Equal(names, want) {
		t.Errorf("later start: the home directory holds %v, want %v", names, want)
	}
	if _, err := os.Stat(filepath.Join(stateVolume, "home.tmp")); !os.IsNotExist(err) {
		t.Errorf("a later start copied again: err = %v", err)
	}
}
