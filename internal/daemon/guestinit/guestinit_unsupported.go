//go:build !linux

// Give the guest filesystem mounts a stub for systems other than Linux, so that
// the package builds there.

package guestinit

import "errors"

// MountFilesystems always fails off Linux.
func MountFilesystems() error {
	return errors.ErrUnsupported
}
