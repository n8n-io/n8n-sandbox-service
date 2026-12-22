// Package remote is the runtime of runner-remote: it runs sandboxes on a
// sandbox platform that a runtime adapter exposes through the RemoteRuntime
// gRPC service (docs/remote-runtime.md).
package remote

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"

	"github.com/n8n-io/sandbox-service/internal/envvar"
	"github.com/n8n-io/sandbox-service/internal/grpctls"
)

// The default limits are those of the Docker runtime, and so are the variables.
const (
	defaultMemoryMB   = 512
	defaultCPUPercent = 100
	defaultPidsMax    = 256
)

// pinnedImagePattern is name@sha256:digest. The adapter runs exactly that
// digest, so a tag alone is not enough.
var pinnedImagePattern = regexp.MustCompile(`^([^@\s]+)@(sha256:[0-9a-f]{64})$`)

// secret is a string that logs and errors print as "[redacted]".
type secret string

func (secret) String() string       { return "[redacted]" }
func (secret) GoString() string     { return "[redacted]" }
func (secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Config holds the configuration of the remote runtime.
type Config struct {
	// AdapterAddr is the host:port of the adapter's gRPC service.
	// Parsed from SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR (required).
	AdapterAddr string
	// AdapterToken is the bearer token the runner sends with each call.
	// Parsed from SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN (required).
	AdapterToken secret
	// AdapterCAFile holds the CA of the adapter's server certificate.
	// Parsed from SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE (required).
	AdapterCAFile string
	// AdapterCertFile and AdapterKeyFile are the optional client certificate
	// (mTLS), both or neither. Parsed from SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE
	// and SANDBOX_RUNNER_REMOTE_ADAPTER_KEY_FILE.
	AdapterCertFile string
	AdapterKeyFile  string
	// DaemonCAFile, DaemonCertFile and DaemonKeyFile are mTLS for the daemon
	// endpoint, all or none. Set by SANDBOX_RUNNER_REMOTE_DAEMON_{CA,CERT,KEY}_FILE.
	DaemonCAFile   string
	DaemonCertFile string
	DaemonKeyFile  string
	// SandboxImage is the sandbox image, pinned as name@sha256:<digest>.
	// Parsed from SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE (required).
	SandboxImage string
	// The limits of each sandbox. Parsed from SANDBOX_RUNNER_DEFAULT_MEMORY_MB,
	// SANDBOX_RUNNER_DEFAULT_CPU_PERCENT and SANDBOX_RUNNER_DEFAULT_PIDS_MAX.
	DefaultMemoryMB   int64
	DefaultCPUPercent int
	DefaultPidsMax    int
}

// LoadConfig reads the configuration from environment variables. Its errors
// name variables. They include the value of a limit, and never a secret.
func LoadConfig() (Config, error) {
	cfg := Config{
		AdapterAddr:       envvar.Get("SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR"),
		AdapterToken:      secret(envvar.Get("SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN")),
		AdapterCAFile:     envvar.Get("SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE"),
		AdapterCertFile:   envvar.Get("SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE"),
		AdapterKeyFile:    envvar.Get("SANDBOX_RUNNER_REMOTE_ADAPTER_KEY_FILE"),
		DaemonCAFile:      envvar.Get("SANDBOX_RUNNER_REMOTE_DAEMON_CA_FILE"),
		DaemonCertFile:    envvar.Get("SANDBOX_RUNNER_REMOTE_DAEMON_CERT_FILE"),
		DaemonKeyFile:     envvar.Get("SANDBOX_RUNNER_REMOTE_DAEMON_KEY_FILE"),
		SandboxImage:      envvar.Get("SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE"),
		DefaultMemoryMB:   defaultMemoryMB,
		DefaultCPUPercent: defaultCPUPercent,
		DefaultPidsMax:    defaultPidsMax,
	}
	// The upper bounds keep the conversions to bytes and to int32 from overflowing.
	if err := errors.Join(
		envvar.IntBetween("SANDBOX_RUNNER_DEFAULT_MEMORY_MB", &cfg.DefaultMemoryMB, 1, math.MaxInt64/mebibyte),
		envvar.IntBetween("SANDBOX_RUNNER_DEFAULT_CPU_PERCENT", &cfg.DefaultCPUPercent, 1, math.MaxInt32),
		envvar.IntBetween("SANDBOX_RUNNER_DEFAULT_PIDS_MAX", &cfg.DefaultPidsMax, 1, math.MaxInt32),
	); err != nil {
		return Config{}, err
	}
	return cfg, cfg.validate()
}

func (cfg Config) validate() error {
	host, port, err := net.SplitHostPort(cfg.AdapterAddr)
	if portNumber, portErr := strconv.Atoi(port); err != nil || host == "" || portErr != nil || portNumber < 1 || portNumber > 65535 {
		return errors.New("SANDBOX_RUNNER_REMOTE_ADAPTER_ADDR must be host:port, with a port from 1 to 65535")
	}
	if cfg.AdapterToken == "" || cfg.AdapterCAFile == "" {
		return errors.New("SANDBOX_RUNNER_REMOTE_ADAPTER_TOKEN and SANDBOX_RUNNER_REMOTE_ADAPTER_CA_FILE must be set")
	}
	if (cfg.AdapterCertFile == "") != (cfg.AdapterKeyFile == "") {
		return errors.New("SANDBOX_RUNNER_REMOTE_ADAPTER_CERT_FILE and SANDBOX_RUNNER_REMOTE_ADAPTER_KEY_FILE must be set together")
	}
	daemonFileIsSet := []bool{cfg.DaemonCAFile != "", cfg.DaemonCertFile != "", cfg.DaemonKeyFile != ""}
	if slices.Contains(daemonFileIsSet, true) && slices.Contains(daemonFileIsSet, false) {
		return errors.New("SANDBOX_RUNNER_REMOTE_DAEMON_CA_FILE, SANDBOX_RUNNER_REMOTE_DAEMON_CERT_FILE and SANDBOX_RUNNER_REMOTE_DAEMON_KEY_FILE must be set together, or none of them")
	}
	if !pinnedImagePattern.MatchString(cfg.SandboxImage) {
		return errors.New("SANDBOX_RUNNER_REMOTE_SANDBOX_IMAGE must be pinned as name@sha256:<64 hex characters>")
	}
	return nil
}

// tlsConfig trusts the configured CA only.
func (cfg Config) tlsConfig() (*tls.Config, error) {
	if cfg.AdapterCertFile != "" {
		return grpctls.NewClientTLSConfig(cfg.AdapterCAFile, cfg.AdapterCertFile, cfg.AdapterKeyFile, "")
	}
	caPEM, err := os.ReadFile(cfg.AdapterCAFile)
	if err != nil {
		return nil, fmt.Errorf("read adapter CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("adapter CA file holds no PEM certificates")
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}, nil
}
