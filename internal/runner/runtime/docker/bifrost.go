// Expose Bifrost inference to isolated Docker guests through a Unix socket.
package docker

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/netpolicy"
	"golang.org/x/net/netutil"
)

const (
	bifrostHost           = "bifrost.n8n.cloud"
	bifrostRequestTimeout = 45 * time.Minute
	maxRelayConnections   = 64
)

func (m *Runtime) startBifrost() error {
	// Only the socket is mounted. The directory stays private to the runner.
	dir, err := os.MkdirTemp("", "bifrost-")
	if err != nil {
		return err
	}
	socket := filepath.Join(dir, "relay.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.Remove(dir)
		return err
	}
	if err := os.Chown(socket, sandboxUID, -1); err != nil {
		_ = listener.Close()
		_ = os.Remove(dir)
		return err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, ControlContext: checkBifrostAddress}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		IdleConnTimeout:       time.Minute,
	}
	server := &http.Server{
		Handler:           bifrostHandler(transport),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      bifrostRequestTimeout,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10, // 16 KiB
	}
	m.bifrostSocket = socket
	m.bifrostServer = server
	go func() {
		defer transport.CloseIdleConnections()
		defer func() { _ = os.Remove(dir) }()
		if err := server.Serve(netutil.LimitListener(listener, maxRelayConnections)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Bifrost relay stopped", "error", err)
		}
	}()
	return nil
}

// Check the resolved address at connect time, including on DNS rotation.
func checkBifrostAddress(_ context.Context, network, address string, _ syscall.RawConn) error {
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil || network != "tcp4" || !endpoint.Addr().IsGlobalUnicast() || endpoint.Port() != 443 {
		return errors.New("invalid Bifrost destination")
	}
	for _, cidr := range netpolicy.PrivateRangesV4 {
		if netip.MustParsePrefix(cidr).Contains(endpoint.Addr()) {
			return errors.New("blocked Bifrost destination")
		}
	}
	return nil
}

func bifrostHandler(transport http.RoundTripper) http.Handler {
	// Rebuild every upstream request. Never pass through routing headers, proxy
	// settings, trailers or a guest-supplied authority. RoundTrip does not follow redirects.
	relay := &httputil.ReverseProxy{Transport: transport, Rewrite: func(proxy *httputil.ProxyRequest) {
		proxy.Out.URL = &url.URL{Scheme: "https", Host: bifrostHost, Path: proxy.In.URL.Path}
		proxy.Out.Host = bifrostHost
		proxy.Out.Trailer = nil
		proxy.Out.Header = make(http.Header)
		for _, key := range []string{"Authorization", "X-Api-Key", "X-Bf-Vk", "X-Bf-Project-Id", "Anthropic-Version", "Anthropic-Beta", "Accept"} {
			if value := proxy.In.Header.Get(key); value != "" {
				proxy.Out.Header.Set(key, value)
			}
		}
		proxy.Out.Header.Set("Content-Type", "application/json")
	}}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method + " " + request.RequestURI {
		case "GET /openai/v1/models", "POST /openai/v1/responses", "POST /openai/v1/chat/completions", "POST /anthropic/v1/messages":
			request.Body = http.MaxBytesReader(writer, request.Body, 16<<20) // 16 MiB
			ctx, cancel := context.WithTimeout(request.Context(), bifrostRequestTimeout)
			defer cancel()
			relay.ServeHTTP(writer, request.WithContext(ctx))
		default:
			writer.WriteHeader(http.StatusForbidden)
		}
	})
}
