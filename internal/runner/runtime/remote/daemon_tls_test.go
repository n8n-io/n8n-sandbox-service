// Tests the mutual TLS to the daemon endpoint against TLS daemons that require
// a client certificate, with the real proxy handlers of the runner on top.

package remote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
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
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

const (
	startedEventLine = `{"seq":0,"type":"started"}` + "\n"
	stdoutEventLine  = `{"seq":1,"type":"stdout","data":"hello\n"}` + "\n"
	exitEventLine    = `{"seq":2,"type":"exit","exit_code":0}` + "\n"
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
	// The reload goes by modification time, which a quick rewrite can leave unchanged.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

// writeDaemonSettings writes the daemon TLS settings: authority as the CA to trust,
// and a client certificate that authority signed.
func writeDaemonSettings(t *testing.T, authority *testCertificate, commonName string) Config {
	t.Helper()
	dir := t.TempDir()
	settings := Config{DaemonCAFile: filepath.Join(dir, "ca.pem"), DaemonCertFile: filepath.Join(dir, "cert.pem"), DaemonKeyFile: filepath.Join(dir, "key.pem")}
	writePEMFile(t, settings.DaemonCAFile, "CERTIFICATE", authority.cert.Raw)
	authority.writeClientCertificate(t, settings, commonName)
	return settings
}

// writeClientCertificate replaces the client certificate and key of settings.
func (authority *testCertificate) writeClientCertificate(t *testing.T, settings Config, commonName string) {
	t.Helper()
	client := newTestCertificate(t, commonName, authority)
	keyDER, err := x509.MarshalPKCS8PrivateKey(client.key)
	if err != nil {
		t.Fatal(err)
	}
	writePEMFile(t, settings.DaemonCertFile, "CERTIFICATE", client.cert.Raw)
	writePEMFile(t, settings.DaemonKeyFile, "PRIVATE KEY", keyDER)
}

// daemonRequest is what a TLS daemon saw of a request.
type daemonRequest struct {
	path             string
	header           http.Header
	protoMajor       int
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

// tlsDaemonOptions say which CA signs the certificate of the daemon and the client
// certificates it accepts, and whether it offers HTTP/2.
type tlsDaemonOptions struct {
	issuer *testCertificate
	http2  bool
}

// startTLSDaemon serves handler over TLS and requires a client certificate.
func startTLSDaemon(t *testing.T, options tlsDaemonOptions, handler http.HandlerFunc) (*httptest.Server, *daemonRequests) {
	t.Helper()
	serverCert := newTestCertificate(t, "daemon", options.issuer)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(options.issuer.cert)
	requests := &daemonRequests{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		seen := daemonRequest{path: request.URL.Path, header: request.Header.Clone(), protoMajor: request.ProtoMajor}
		if len(request.TLS.PeerCertificates) > 0 {
			seen.clientCommonName = request.TLS.PeerCertificates[0].Subject.CommonName
		}
		requests.mutex.Lock()
		requests.seen = append(requests.seen, seen)
		requests.mutex.Unlock()
		handler(writer, request)
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert.cert.Raw}, PrivateKey: serverCert.key}},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: clientCAs, MinVersion: tls.VersionTLS13,
	}
	server.EnableHTTP2 = options.http2
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, requests
}

// serveHealthyDaemon answers the health check, and a request for a file.
func serveHealthyDaemon(writer http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(writer, "file content")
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

// serveRunner serves the proxy handlers of the runner on runtime, without the middleware around them.
func serveRunner(t *testing.T, runtime *Runtime) *httptest.Server {
	t.Helper()
	cfg := &config.Config{MaxFileBytes: 32 << 20} // 32 MiB
	recorder := metrics.NewRunnerRecorder(false)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sandboxes/{id}/files/content", runner.ProxyHandler(runtime, cfg, recorder))
	mux.HandleFunc("PUT /sandboxes/{id}/files", runner.UploadProxyHandler(runtime, cfg, recorder))
	mux.HandleFunc("POST /sandboxes/{id}/executions", runner.ExecProxyHandler(runtime, cfg, recorder))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// sendToRunner sends a request for route of the sandbox to the runner server.
func sendToRunner(ctx context.Context, t *testing.T, server *httptest.Server, method, route string, body io.Reader) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, method, server.URL+"/sandboxes/"+testSandboxID+route, body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// fetchFromRunner is sendToRunner for a response that is read whole.
func fetchFromRunner(t *testing.T, server *httptest.Server, method, route string, body io.Reader) (int, string) {
	t.Helper()
	response := sendToRunner(t.Context(), t, server, method, route, body)
	content, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(content)
}

func TestCreatePresentsTheClientCertificateAndTrustsOnlyTheConfiguredCA(t *testing.T) {
	authority, other := newTestCertificate(t, "test CA", nil), newTestCertificate(t, "other CA", nil)
	settings := writeDaemonSettings(t, authority, "runner")
	daemon, requests := startTLSDaemon(t, tlsDaemonOptions{issuer: authority}, serveHealthyDaemon)
	createTLSSandbox(t, daemon.URL, settings)
	if seen := requests.recordedRequests(); len(seen) == 0 || seen[0].path != "/gateway/healthz" || seen[0].clientCommonName != "runner" || seen[0].header.Get("X-Gateway-Key") != "gateway-key" {
		t.Errorf("health check = %+v, want /gateway/healthz with the client certificate and the endpoint's header", seen)
	}

	// A certificate that fails the check is retried until the budget ends, and the error names the cause.
	untrusted, _ := startTLSDaemon(t, tlsDaemonOptions{issuer: other}, serveHealthyDaemon)
	runtime := prepareTLSRuntime(t, newFakeAdapter(untrusted.URL), settings)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := runtime.CreateSandbox(ctx, testSandboxID, nil); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Errorf("create error = %v, want one that names an unknown authority", err)
	}
}

func TestProxiedRequestUploadAndExecStreamGoOverMTLS(t *testing.T) {
	authority := newTestCertificate(t, "test CA", nil)
	release := make(chan struct{})
	daemon, requests := startTLSDaemon(t, tlsDaemonOptions{issuer: authority}, func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodPut:
			digest := sha256.New()
			size, _ := io.Copy(digest, request.Body)
			_, _ = fmt.Fprintf(writer, "%d %x", size, digest.Sum(nil))
		case http.MethodPost:
			_, _ = io.WriteString(writer, startedEventLine)
			writer.(http.Flusher).Flush()
			select {
			case <-release:
			case <-request.Context().Done():
				return
			}
			_, _ = io.WriteString(writer, stdoutEventLine+exitEventLine)
		default:
			serveHealthyDaemon(writer, request)
		}
	})
	runtime, _ := createTLSSandbox(t, daemon.URL, writeDaemonSettings(t, authority, "runner"))
	front := serveRunner(t, runtime)

	if status, body := fetchFromRunner(t, front, http.MethodGet, "/files/content", nil); status != http.StatusOK || body != "file content" {
		t.Errorf("proxied request: status %d, body %q", status, body)
	}
	content := bytes.Repeat([]byte("0123456789abcdef"), 8<<16) // 8 MiB
	wantAnswer := fmt.Sprintf("%d %x", len(content), sha256.Sum256(content))
	if status, body := fetchFromRunner(t, front, http.MethodPut, "/files", bytes.NewReader(content)); status != http.StatusOK || body != wantAnswer {
		t.Errorf("large upload: status %d, body %q, want 200 %q", status, body, wantAnswer)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader := bufio.NewReader(sendToRunner(ctx, t, front, http.MethodPost, "/executions", strings.NewReader(`{"command":"echo hello"}`)).Body)
	// The daemon holds back the rest, so the first event arrives only if nothing buffers the stream.
	first, err := reader.ReadString('\n')
	close(release)
	rest, _ := io.ReadAll(reader)
	if err != nil || first != startedEventLine || string(rest) != stdoutEventLine+exitEventLine {
		t.Errorf("exec stream = %q then %q (%v)", first, rest, err)
	}

	for _, seen := range requests.recordedRequests()[1:] { // after the health check
		if seen.clientCommonName != "runner" || seen.header.Get("X-Gateway-Key") != "gateway-key" {
			t.Errorf("request %+v lacks the client certificate or the endpoint's header", seen)
		}
	}
}

func TestRotatedClientCertificateIsUsedByTheNextConnection(t *testing.T) {
	authority := newTestCertificate(t, "test CA", nil)
	settings := writeDaemonSettings(t, authority, "runner")
	daemon, requests := startTLSDaemon(t, tlsDaemonOptions{issuer: authority}, serveHealthyDaemon)
	daemon.Config.SetKeepAlivesEnabled(false) // each request opens a connection
	runtime, _ := createTLSSandbox(t, daemon.URL, settings)
	authority.writeClientCertificate(t, settings, "runner-renewed")
	fetchFromRunner(t, serveRunner(t, runtime), http.MethodGet, "/files/content", nil)

	if seen := requests.recordedRequests(); len(seen) != 2 || seen[0].clientCommonName != "runner" || seen[1].clientCommonName != "runner-renewed" {
		t.Errorf("requests = %+v, want the health check with runner and the request after the rotation with runner-renewed", seen)
	}
}

func TestDaemonTransportKeepsNoProxyAndNegotiatesHTTP2OnlyWhenTheDaemonOffersIt(t *testing.T) {
	authority := newTestCertificate(t, "test CA", nil)
	settings := writeDaemonSettings(t, authority, "runner")
	transport, err := settings.newDaemonTransport()
	if err != nil {
		t.Fatal(err)
	}
	if transport.(daemonTLSTransport).Proxy != nil {
		t.Error("the transport uses a proxy from the environment")
	}
	for _, protocol := range []struct {
		name      string
		http2     bool
		wantMajor int
	}{{name: "daemon without HTTP/2", wantMajor: 1}, {name: "daemon with HTTP/2", http2: true, wantMajor: 2}} {
		t.Run(protocol.name, func(t *testing.T) {
			daemon, requests := startTLSDaemon(t, tlsDaemonOptions{issuer: authority, http2: protocol.http2}, serveHealthyDaemon)
			createTLSSandbox(t, daemon.URL, settings)
			if seen := requests.recordedRequests(); len(seen) == 0 || seen[0].protoMajor != protocol.wantMajor {
				t.Errorf("requests = %+v, want HTTP major version %d", seen, protocol.wantMajor)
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
	daemon, _ := startTLSDaemon(t, tlsDaemonOptions{issuer: authority}, serveHealthyDaemon)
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
