package daemon

import (
	"os"
	"syscall"

	"github.com/n8n-io/sandbox-service/internal/daemon/rootphase"
)

func commandSysProcAttr() *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if os.Geteuid() == 0 {
		attr.Credential = &syscall.Credential{
			Uid: rootphase.SandboxUID,
			Gid: rootphase.SandboxGID,
		}
	}
	return attr
}
