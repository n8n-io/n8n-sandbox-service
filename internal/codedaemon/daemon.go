// This file sets up the HTTP server, health probe, and client source guard.

package codedaemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

// Daemon serves runner requests over HTTP inside the sandbox.
type Daemon struct {
	cfg   Config
	lanes chan struct{} // One token per occupied lane; capacity is the lane limit.
	gate  *taskGate

	tasksMu       sync.Mutex
	taskStateByID map[string]taskState
	// Closed when the terminal event of a taskPublishing task has been sent.
	publishedByTaskID map[string]chan struct{}

	supervisor *supervisor
	outputs    outputStore
}

func New(cfg Config) *Daemon {
	cfg.Limits = cfg.Limits.withDefaults()
	if cfg.RuntimeLogWrites <= 0 {
		cfg.RuntimeLogWrites = defaultRuntimeLogWrites
	}
	if cfg.MaxTimeout <= 0 {
		cfg.MaxTimeout = defaultMaxTaskTimeout
	}
	if cfg.OutputTTL <= 0 {
		cfg.OutputTTL = defaultOutputTTL
	}
	if cfg.RetainedBytes <= 0 {
		cfg.RetainedBytes = defaultRetainedBytes
	}
	return &Daemon{
		cfg: cfg, lanes: make(chan struct{}, max(1, cfg.MaxConcurrency)), taskStateByID: make(map[string]taskState),
		publishedByTaskID: make(map[string]chan struct{}),
		gate:              newTaskGate(),
		supervisor:        newSupervisor(cfg),
		outputs:           outputStore{outputsByTaskID: make(map[string]*retainedOutputs), maxBytes: int64(cfg.RetainedBytes)},
	}
}

// Handler registers the runner's routes and applies the client source guard by default.
func (d *Daemon) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !d.supervisor.isHealthy() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /tasks", d.handleTask)
	mux.HandleFunc("DELETE /tasks/{taskId}", d.handleCancel)
	mux.HandleFunc("GET /tasks/{taskId}/outputs/{path...}", d.handleOutput)
	mux.HandleFunc("POST /drain", d.handleDrain)
	if d.cfg.AllowLocalClients {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The runner connects from outside the sandbox network namespace.
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || isLocalAddress(net.ParseIP(host)) {
			rejectAdmission(w, r, "local clients are not allowed", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Close prevents worker startup, waits for any existing worker to exit and be
// reaped, and removes all retained outputs.
func (d *Daemon) Close() {
	d.supervisor.close()
	d.outputs.close()
}

// isLocalAddress identifies loopback and sandbox interface addresses. If the
// source cannot be checked, it treats the request as local so it is rejected.
func isLocalAddress(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// Run opens the listener and serves until the context is canceled or serving fails.
func (d *Daemon) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", d.cfg.ListenAddr)
	if err != nil {
		return err
	}
	return d.serve(ctx, listener)
}

// serve runs the HTTP server on an open listener and forces it closed if graceful shutdown fails.
func (d *Daemon) serve(ctx context.Context, listener net.Listener) error {
	defer d.Close()
	srv := &http.Server{
		Handler: d.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute,
		// Cancelling the daemon also cancels active task requests.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Serve(listener) }()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		// Stop the runtime so disconnected handlers waiting for task cleanup
		// can release their lanes and directories during HTTP shutdown.
		d.Close()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := srv.Shutdown(shutdown)
		if err != nil {
			_ = srv.Close()
		}
		if serveErr := <-stopped; !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		return err
	}
}
