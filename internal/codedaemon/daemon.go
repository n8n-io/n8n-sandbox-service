// This file sets up the HTTP server, health probe, and client source guard.

package codedaemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/n8n-io/sandbox-service/internal/daemontoken"
)

// Daemon serves runner requests over HTTP inside the sandbox.
type Daemon struct {
	cfg   Config
	lanes chan struct{} // One token per occupied lane; capacity is the lane limit.

	tasks      taskRegistry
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
		cfg: cfg, lanes: make(chan struct{}, max(1, cfg.MaxConcurrency)),
		tasks:      newTaskRegistry(),
		supervisor: newSupervisor(cfg),
		outputs:    outputStore{outputsByTaskID: make(map[string]*retainedOutputs), maxBytes: int64(cfg.RetainedBytes)},
	}
}

// Handler serves the runner's routes. With cfg.Token set, it first requires
// that token on every route.
func (d *Daemon) Handler() http.Handler {
	routes := d.sourceGuardedRoutes()
	if d.cfg.Token == "" {
		return routes
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !daemontoken.IsAuthorized(request, d.cfg.Token) {
			writer.Header().Set("WWW-Authenticate", "Bearer")
			rejectAdmission(writer, request, "unauthorized", http.StatusUnauthorized)
			return
		}
		routes.ServeHTTP(writer, request)
	})
}

// sourceGuardedRoutes registers the runner's routes and applies the client source guard by default.
func (d *Daemon) sourceGuardedRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, _ *http.Request) {
		if !d.supervisor.isHealthy() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writer.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /tasks", d.handleTask)
	mux.HandleFunc("DELETE /tasks/{taskId}", d.handleCancel)
	mux.HandleFunc("GET /tasks/{taskId}/outputs/{path...}", d.handleOutput)
	if d.cfg.AllowLocalClients {
		return mux
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// The runner connects from outside the sandbox network namespace.
		host, _, err := net.SplitHostPort(request.RemoteAddr)
		if err != nil || isLocalAddress(net.ParseIP(host)) {
			rejectAdmission(writer, request, "local clients are not allowed", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(writer, request)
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
		if network, ok := addr.(*net.IPNet); ok && network.IP.Equal(ip) {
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
