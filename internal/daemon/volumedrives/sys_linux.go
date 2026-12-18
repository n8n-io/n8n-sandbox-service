//go:build linux

// Implement the system calls of the volume drive mounter on Linux.

package volumedrives

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// System is the real system calls.
func System() Sys {
	return linuxSys{}
}

type linuxSys struct{}

func (linuxSys) DeviceSize(device string) (uint64, error) {
	file, err := os.Open(device) //nolint:gosec // devicePath builds device as /dev/vd plus a letter, from a drive index that ParseRequest checks.
	if err != nil {
		return 0, err
	}
	defer file.Close()
	size, err := file.Seek(0, io.SeekEnd)
	return uint64(size), err //nolint:gosec // Seek to the end returns the device size, or 0 with an error.
}

func (linuxSys) FlushBuffers(device string) error {
	file, err := os.Open(device) //nolint:gosec // devicePath builds device as /dev/vd plus a letter, from a drive index that ParseRequest checks.
	if err != nil {
		return err
	}
	defer file.Close()
	return unix.IoctlSetInt(int(file.Fd()), unix.BLKFLSBUF, 0)
}

func (linuxSys) MakeMountPoint(path string) error {
	return makeMountPoint("/", path, 0)
}

// Mount goes by path: makeMountPoint found no symlink on it, only directories
// root owns and no one else can write, and nothing else runs in the guest while
// the daemon holds root.
func (linuxSys) Mount(device, path string) error {
	return unix.Mount(device, path, "ext4", unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOSUID, "noload")
}
