// Tests the mutual TLS to the daemon endpoint against TLS daemons that require
// a client certificate, with the real proxy handler of the runner on top.

package remote

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

// testCertificate is a throwaway certificate for 127.0.0.1.
type testCertificate struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

var testCertificateSerial atomic.Int64

// newTestCertificate returns a certificate that a server and a client can use,
// signed by issuer, or a self-signed CA when issuer is nil.
func newTestCertificate(t *testing.T, commonName string, issuer *testCertificate) *testCertificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(testCertificateSerial.Add(1)), Subject: pkix.Name{CommonName: commonName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: issuer == nil,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	parent, parentKey := template, key
	if issuer != nil {
		parent, parentKey = issuer.cert, issuer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCertificate{cert: cert, key: key}
}

func writePEMFile(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeDaemonSettings writes the daemon TLS settings: authority as the CA to trust,
// and a client certificate that authority signed.
func writeDaemonSettings(t *testing.T, authority *testCertificate, commonName string) Config {
	t.Helper()
	dir := t.TempDir()
	settings := Config{DaemonCAFile: filepath.Join(dir, "ca.pem"), DaemonCertFile: filepath.Join(dir, "cert.pem"), DaemonKeyFile: filepath.Join(dir, "key.pem")}
	client := newTestCertificate(t, commonName, authority)
	keyDER, err := x509.MarshalPKCS8PrivateKey(client.key)
	if err != nil {
		t.Fatal(err)
	}
	writePEMFile(t, settings.DaemonCAFile, "CERTIFICATE", authority.cert.Raw)
	writePEMFile(t, settings.DaemonCertFile, "CERTIFICATE", client.cert.Raw)
	writePEMFile(t, settings.DaemonKeyFile, "PRIVATE KEY", keyDER)
	return settings
}

// daemonRequest is what a TLS daemon saw of a request.
type daemonRequest struct {
	path             string
	header           http.Header
	clientCommonName string
}

// daemonRequests records the requests of a TLS daemon.
type daemonRequests struct {
	mutex sync.Mutex
	seen  []daemonRequest
}

func (requests *daemonRequests) recordedRequests() []daemonRequest {
	requests.mutex.Lock()
	defer requests.mutex.Unlock()
	return append([]daemonRequest(nil), requests.seen...)
}

// startTLSDaemon serves a file over TLS for any request, and requires a client
// certificate that issuer signed. issuer also signs the certificate of the daemon.
func startTLSDaemon(t *testing.T, issuer *testCertificate) (*httptest.Server, *daemonRequests) {
	t.Helper()
	serverCert := newTestCertificate(t, "daemon", issuer)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(issuer.cert)
	requests := &daemonRequests{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		seen := daemonRequest{path: request.URL.Path, header: request.Header.Clone()}
		if len(request.TLS.PeerCertificates) > 0 {
			seen.clientCommonName = request.TLS.PeerCertificates[0].Subject.CommonName
		}
		requests.mutex.Lock()
		requests.seen = append(requests.seen, seen)
		requests.mutex.Unlock()
		_, _ = io.WriteString(writer, "file content")
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert.cert.Raw}, PrivateKey: serverCert.key}},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: clientCAs, MinVersion: tls.VersionTLS13,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, requests
}

// prepareTLSRuntime prepares a runtime that has the daemon TLS settings.
func prepareTLSRuntime(t *testing.T, adapter *fakeAdapter, settings Config) *Runtime {
	t.Helper()
	runtime := prepareTestRuntime(t, adapter)
	transport, err := settings.newDaemonTransport()
	if err != nil {
		t.Fatal(err)
	}
	runtime.daemonClient.Transport = transport
	return runtime
}

// createTLSSandbox creates a sandbox whose daemon is at daemonURL, with an endpoint header.
func createTLSSandbox(t *testing.T, daemonURL string, settings Config) (*Runtime, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter(daemonURL + "/gateway")
	adapter.daemonHeaders = map[string]string{"X-Gateway-Key": "gateway-key"}
	adapter.info.StopKeeps, adapter.kept = pb.StopKeeps_STOP_KEEPS_FILES, pb.StopKeeps_STOP_KEEPS_FILES
	runtime := prepareTLSRuntime(t, adapter, settings)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := runtime.CreateSandbox(ctx, testSandboxID, nil); err != nil {
		t.Fatal(err)
	}
	return runtime, adapter
}

// serveRunner serves the proxy handler of the runner on runtime, without the middleware around it.
func serveRunner(t *testing.T, runtime *Runtime) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sandboxes/{id}/files/content", runner.ProxyHandler(runtime, &config.Config{}, metrics.NewRunnerRecorder(false)))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestCreatePresentsTheClientCertificateAndTrustsOnlyTheConfiguredCA(t *testing.T) {
	authority, other := newTestCertificate(t, "test CA", nil), newTestCertificate(t, "other CA", nil)
	settings := writeDaemonSettings(t, authority, "runner")
	daemon, requests := startTLSDaemon(t, authority)
	createTLSSandbox(t, daemon.URL, settings)
	if seen := requests.recordedRequests(); len(seen) == 0 || seen[0].path != "/gateway/healthz" || seen[0].clientCommonName != "runner" || seen[0].header.Get("X-Gateway-Key") != "gateway-key" {
		t.Errorf("health check = %+v, want /gateway/healthz with the client certificate and the endpoint's header", seen)
	}

	// A certificate that fails the check is retried until the budget ends, and the error names the cause.
	untrusted, _ := startTLSDaemon(t, other)
	runtime := prepareTLSRuntime(t, newFakeAdapter(untrusted.URL), settings)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := runtime.CreateSandbox(ctx, testSandboxID, nil); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Errorf("create error = %v, want one that names an unknown authority", err)
	}
}

func TestProxiedRequestPresentsTheClientCertificate(t *testing.T) {
	authority := newTestCertificate(t, "test CA", nil)
	daemon, requests := startTLSDaemon(t, authority)
	runtime, _ := createTLSSandbox(t, daemon.URL, writeDaemonSettings(t, authority, "runner"))
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, serveRunner(t, runtime).URL+"/sandboxes/"+testSandboxID+"/files/content", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || string(body) != "file content" {
		t.Errorf("proxied request: status %d, body %q", response.StatusCode, body)
	}
	// The first request is the health check of the create.
	if seen := requests.recordedRequests(); len(seen) != 2 || seen[1].clientCommonName != "runner" || seen[1].header.Get("X-Gateway-Key") != "gateway-key" {
		t.Errorf("requests = %+v, want the proxied one with the client certificate and the endpoint's header", seen)
	}
}

func TestDaemonTransportIgnoresTheEnvironmentProxy(t *testing.T) {
	settings := writeDaemonSettings(t, newTestCertificate(t, "test CA", nil), "runner")
	transport, err := settings.newDaemonTransport()
	if err != nil {
		t.Fatal(err)
	}
	if transport.(daemonTLSTransport).Proxy != nil {
		t.Error("the transport uses a proxy from the environment")
	}
}

// newTestConfigWithDaemonTLS returns a Config for New with daemon TLS settings.
func newTestConfigWithDaemonTLS(t *testing.T) Config {
	t.Helper()
	cfg := writeDaemonSettings(t, newTestCertificate(t, "test CA", nil), "runner")
	cfg.AdapterAddr, cfg.AdapterToken, cfg.AdapterCAFile, cfg.SandboxImage = "adapter.example:443", "token", cfg.DaemonCAFile, testImage
	return cfg
}

func TestNewBuildsTheDaemonTransportFromTheSettings(t *testing.T) {
	newRuntimeFrom := func(cfg Config) *Runtime {
		runtime, err := New(&config.Config{RunnerID: testRunnerID}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runtime.connection.Close() })
		return runtime
	}
	cfg := newTestConfigWithDaemonTLS(t)
	withDaemonTLS := newRuntimeFrom(cfg)
	cfg.DaemonCAFile, cfg.DaemonCertFile, cfg.DaemonKeyFile = "", "", ""
	withoutDaemonTLS := newRuntimeFrom(cfg)
	if _, ok := withDaemonTLS.DaemonTransport().(daemonTLSTransport); !ok {
		t.Errorf("with daemon TLS settings: DaemonTransport = %T, want daemonTLSTransport", withDaemonTLS.DaemonTransport())
	}
	if withoutDaemonTLS.DaemonTransport() != http.RoundTripper(runnerruntime.NoProxyTransport) {
		t.Errorf("without daemon TLS settings: DaemonTransport = %T, want NoProxyTransport", withoutDaemonTLS.DaemonTransport())
	}
}

func TestInvalidDaemonTLSFilesFailStartup(t *testing.T) {
	for name, breakSettings := range map[string]func(*Config){
		"a CA file that is not PEM": func(cfg *Config) {
			cfg.DaemonCAFile = filepath.Join(t.TempDir(), "ca.pem") // not the adapter's CA file
			_ = os.WriteFile(cfg.DaemonCAFile, []byte("not PEM"), 0o600)
		},
		"a key that does not match the certificate": func(cfg *Config) { cfg.DaemonKeyFile = newTestConfigWithDaemonTLS(t).DaemonKeyFile },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := newTestConfigWithDaemonTLS(t)
			breakSettings(&cfg)
			_, transportErr := cfg.newDaemonTransport()
			_, newErr := New(&config.Config{RunnerID: testRunnerID}, cfg)
			for _, err := range []error{transportErr, newErr} {
				if err == nil || !strings.Contains(err.Error(), "load the daemon TLS settings") {
					t.Errorf("error = %v, want one about the daemon TLS settings", err)
				}
			}
		})
	}
}

// syncBuffer is a bytes.Buffer that goroutines can write to.
type syncBuffer struct {
	mutex   sync.Mutex
	content bytes.Buffer
}

func (buffer *syncBuffer) Write(written []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.content.Write(written)
}

func (buffer *syncBuffer) String() string {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.content.String()
}

// closeRecorder is a request body that notes its Close.
type closeRecorder struct {
	io.Reader
	closed bool
}

func (recorder *closeRecorder) Close() error {
	recorder.closed = true
	return nil
}

func TestPlainHTTPEndpointFailsAtOnceWhenDaemonTLSIsSet(t *testing.T) {
	authority := newTestCertificate(t, "test CA", nil)
	var plainRequests atomic.Int32
	plainDaemon := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { plainRequests.Add(1) }))
	t.Cleanup(plainDaemon.Close)
	daemon, _ := startTLSDaemon(t, authority)
	runtime, adapter := createTLSSandbox(t, daemon.URL, writeDaemonSettings(t, authority, "runner"))

	warnings := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(warnings, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	// A wake and a create that get a plain http endpoint. A retry would run into the context.
	if err := runtime.StopSandbox(context.Background(), testSandboxID); err != nil {
		t.Fatal(err)
	}
	adapter.mutex.Lock()
	adapter.daemonBaseURL = plainDaemon.URL
	adapter.mutex.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, wakeErr := runtime.EnsureSandboxRunning(ctx, testSandboxID)
	_, createErr := runtime.CreateSandbox(ctx, "550e8400-e29b-41d4-a716-446655440001", nil)
	if !errors.Is(wakeErr, errDaemonNotHTTPS) || !errors.Is(createErr, errDaemonNotHTTPS) || ctx.Err() != nil {
		t.Errorf("wake error = %v, create error = %v, context error = %v; want both errors at once", wakeErr, createErr, ctx.Err())
	}
	if plainRequests.Load() != 0 {
		t.Errorf("the plain daemon got %d requests, want none", plainRequests.Load())
	}
	for _, want := range []string{"remote runtime: daemon wait after wake failed", "remote runtime: create failed", "sandbox_id=" + testSandboxID} {
		if !strings.Contains(warnings.String(), want) {
			t.Errorf("warnings %q lack %q", warnings, want)
		}
	}

	body := &closeRecorder{Reader: strings.NewReader("body")}
	request, _ := http.NewRequest(http.MethodPut, plainDaemon.URL, body)
	if _, err := runtime.DaemonTransport().RoundTrip(request); !errors.Is(err, errDaemonNotHTTPS) || !body.closed {
		t.Errorf("RoundTrip error = %v, body closed = %v; want a refusal and a closed body", err, body.closed)
	}
}
