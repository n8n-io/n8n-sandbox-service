package guestinit

import "os"

// RunsAsGuestDaemon reports whether this is the daemon of a Firecracker guest:
// root, as PID 1 or as the child of PID 1 (tini; a guest snapshot built before
// tini has the daemon as init). A Docker daemon runs as uid 1000.
func RunsAsGuestDaemon() bool {
	return os.Geteuid() == 0 && (os.Getpid() == 1 || os.Getppid() == 1)
}
