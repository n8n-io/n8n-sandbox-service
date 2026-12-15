package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const runMainEnv = "SANDBOX_DAEMON_TEST_RUN_MAIN"

// A sandbox user can start the daemon binary with build parameters. It must
// then end with an error: no build, and no second daemon either.
func TestBuildParametersGetOnlyAnErrorOutsideABuilder(t *testing.T) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestBuildParametersGetOnlyAnErrorOutsideABuilder$")
	cmd.Env = append(os.Environ(), runMainEnv+"=1",
		"SANDBOX_VOLUME_BUILD_TAR_BYTES=1024",
		"SANDBOX_VOLUME_BUILD_ENTRIES=1",
		"SANDBOX_VOLUME_BUILD_CONTENT_BYTES=0",
		"SANDBOX_VOLUME_BUILD_DECOMPRESSED_BYTES=1024",
	)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	// Wait returns this long after the process ends, even if a child of it
	// still holds the output open.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case err := <-exited:
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("the daemon ended with %v, want exit status 1\n%s", err, output.String())
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		// The output is the copying goroutines' until Wait returns.
		<-exited //nolint:errcheck // The kill causes the Wait error.
		t.Fatalf("the daemon kept running\n%s", output.String())
	}
	if !strings.Contains(output.String(), "volume build refused") {
		t.Errorf("no refusal in the output:\n%s", output.String())
	}
	for _, unwanted := range []string{"daemon starting", "daemon listening", "volume build finished"} {
		if strings.Contains(output.String(), unwanted) {
			t.Errorf("the daemon went on to %q:\n%s", unwanted, output.String())
		}
	}
}

// A daemon started with SANDBOX_DAEMON_TOKEN requires it on every request, and
// a command it runs does not see it.
func TestDaemonRequiresItsTokenAndKeepsItFromCommands(t *testing.T) {
	const token = "test-daemon-token"
	if os.Getenv(runMainEnv) == "1" {
		// The test binary parsed its own flags already; main parses these.
		os.Args = []string{os.Args[0], "-listen-addr=" + os.Getenv("SANDBOX_DAEMON_TEST_LISTEN_ADDR")}
		main()
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("a daemon started as root serves only the volume mount until it gets one")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDaemonRequiresItsTokenAndKeepsItFromCommands$")
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "SANDBOX_DAEMON_TEST_LISTEN_ADDR="+address, "SANDBOX_DAEMON_TOKEN="+token)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Wait() })

	send := func(method, path, body, authorization string) (int, string) {
		request, err := http.NewRequestWithContext(t.Context(), method, "http://"+address+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return 0, err.Error()
		}
		defer response.Body.Close()
		responseBody, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(responseBody)
	}

	deadline := time.Now().Add(30 * time.Second)
	for status, _ := send(http.MethodGet, "/healthz", "", "Bearer "+token); status != http.StatusOK; status, _ = send(http.MethodGet, "/healthz", "", "Bearer "+token) {
		if time.Now().After(deadline) {
			t.Fatalf("the daemon never answered /healthz\n%s", output.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	if status, _ := send(http.MethodGet, "/healthz", "", ""); status != http.StatusUnauthorized {
		t.Errorf("/healthz without a token: status = %d, want 401", status)
	}
	if status, _ := send(http.MethodGet, "/healthz", "", "Bearer wrong"); status != http.StatusUnauthorized {
		t.Errorf("/healthz with a wrong token: status = %d, want 401", status)
	}

	status, body := send(http.MethodPost, "/executions", `{"command":"echo \"[$SANDBOX_DAEMON_TOKEN]\"; env"}`, "Bearer "+token)
	if status != http.StatusOK {
		t.Fatalf("execution: status = %d: %s", status, body)
	}
	if strings.Contains(body, token) || strings.Contains(body, "SANDBOX_DAEMON_TOKEN") {
		t.Errorf("a command saw the token:\n%s", body)
	}
	if !strings.Contains(body, "[]") {
		t.Errorf("the command's output is missing:\n%s", body)
	}
}
