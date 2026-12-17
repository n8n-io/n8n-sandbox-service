// Drop a daemon from root to the sandbox user when it runs as root.

package rootphase

import (
	"fmt"
	"os"
	"syscall"
)

// The sandbox user, which a daemon runs as after the root phase.
const (
	SandboxUID  = 1000
	SandboxGID  = 1000
	sandboxHome = "/home/user"
)

// DropRoot switches a daemon running as root to the sandbox user. It does
// nothing for any other user.
func DropRoot() error {
	if os.Geteuid() != 0 {
		return nil
	}

	if err := syscall.Setgroups(nil); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	if err := syscall.Setgid(SandboxGID); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	if err := syscall.Setuid(SandboxUID); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}
	if err := os.Setenv("HOME", sandboxHome); err != nil {
		return fmt.Errorf("set HOME: %w", err)
	}
	return nil
}
