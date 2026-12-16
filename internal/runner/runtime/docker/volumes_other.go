//go:build !linux

// Make the nosuid and nodev mount steps of volumes fail on systems other than
// Linux, so that the package builds there.

package docker

import "errors"

var errVolumesNeedLinux = errors.New("volumes on Docker need a Linux runner")

func setNoSuidNoDev(string) error { return errVolumesNeedLinux }

func checkNoSuidNoDev(string) error { return errVolumesNeedLinux }
