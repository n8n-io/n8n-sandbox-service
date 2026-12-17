//go:build !linux

// Package guestinit: off Linux, only a stub so the daemon builds.
package guestinit

import "errors"

// MountFilesystems always fails off Linux.
func MountFilesystems() error {
	return errors.ErrUnsupported
}
