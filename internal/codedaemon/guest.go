// Run the code daemon as the init of a Firecracker guest: mount the guest
// filesystems, then serve the root phase and the tasks.

package codedaemon

import (
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/n8n-io/sandbox-service/internal/daemon/guestinit"
	"github.com/n8n-io/sandbox-service/internal/daemon/rootphase"
	"github.com/n8n-io/sandbox-service/internal/daemon/volumedrives"
)

// RunInGuest never returns. Exiting as init panics the guest, which fails the
// golden snapshot build.
func RunInGuest(cfg Config) {
	if err := guestinit.MountFilesystems(); err != nil {
		slog.Error("mount guest filesystems", "error", err)
		os.Exit(1)
	}
	slog.Info("guest filesystems mounted")

	var tasksHandler atomic.Pointer[http.Handler]
	startTasks := func([]volumedrives.Volume) error {
		if err := cfg.LoadRuntime(); err != nil {
			return err
		}
		handler := New(cfg).Handler()
		tasksHandler.Store(&handler)
		return nil
	}
	root := rootphase.New(rootphase.DropRoot, startTasks)
	server := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: root.Wrap(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if handler := tasksHandler.Load(); handler != nil {
				(*handler).ServeHTTP(writer, request)
				return
			}
			// Only GET /healthz reaches here as root. After root was dropped
			// without volumes, there is no runtime.
			if os.Geteuid() == 0 {
				writer.WriteHeader(http.StatusOK)
				return
			}
			writer.WriteHeader(http.StatusServiceUnavailable)
		})),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
	}
	slog.Error("code daemon exited", "error", server.ListenAndServe())
	os.Exit(1)
}
