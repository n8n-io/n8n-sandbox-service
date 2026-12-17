//go:build linux

// Package guestinit mounts what a container runtime would give a sandbox, in a
// Firecracker guest whose init is the daemon: /proc, /sys, /dev/pts and
// /dev/shm, and the /dev links into /proc.
package guestinit

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

type mount struct {
	source, target, fstype string
	flags                  uintptr
	data                   string
}

// As Docker mounts them in a container, with its 64 MiB /dev/shm. gid 5 is the
// image's tty group.
var mounts = []mount{
	{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
	{"sysfs", "/sys", "sysfs", unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
	{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620,gid=5"},
	{"shm", "/dev/shm", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, "mode=1777,size=65536k"},
}

var links = []struct{ target, path string }{
	{"pts/ptmx", "/dev/ptmx"},
	{"/proc/self/fd", "/dev/fd"},
	{"/proc/self/fd/0", "/dev/stdin"},
	{"/proc/self/fd/1", "/dev/stdout"},
	{"/proc/self/fd/2", "/dev/stderr"},
}

// MountFilesystems mounts them and creates the links, stopping at the first
// failure. It goes by path, so it has to run as root before anything else runs
// in the guest.
func MountFilesystems() error {
	for _, mnt := range mounts {
		if err := makeDir(mnt.target); err != nil {
			return fmt.Errorf("create %s: %w", mnt.target, err)
		}
		if err := unix.Mount(mnt.source, mnt.target, mnt.fstype, mnt.flags, mnt.data); err != nil {
			return fmt.Errorf("mount %s on %s: %w", mnt.fstype, mnt.target, err)
		}
	}
	// The link replaces the device node devtmpfs made.
	if err := os.Remove("/dev/ptmx"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove /dev/ptmx: %w", err)
	}
	for _, link := range links {
		if err := os.Symlink(link.target, link.path); err != nil {
			return fmt.Errorf("link %s to %s: %w", link.path, link.target, err)
		}
	}
	return nil
}

// makeDir creates path unless it is a directory already, refusing a symlink or
// another file there.
func makeDir(path string) error {
	err := os.Mkdir(path, 0o755) //nolint:gosec // mount point: the mounted filesystem sets the visible mode
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is a symlink or not a directory", path)
	}
	return nil
}
