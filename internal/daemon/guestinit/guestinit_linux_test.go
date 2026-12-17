//go:build linux

package guestinit

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMakeDirRefusesASymlinkOrAFile(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := makeDir(filepath.Join(root, "dir")); err != nil {
		t.Errorf("makeDir(dir) = %v, want nil", err)
	}
	if err := makeDir(filepath.Join(root, "new")); err != nil {
		t.Errorf("makeDir(new) = %v, want nil", err)
	}
	for _, name := range []string{"link", "file"} {
		if err := makeDir(filepath.Join(root, name)); err == nil {
			t.Errorf("makeDir(%s) = nil, want it refused", name)
		}
	}
}
