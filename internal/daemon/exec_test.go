package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestHandleExecReturnsPromptlyForBackgroundCommand(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var exit Response
	start := time.Now()
	err := HandleExec(ctx, "sleep 30 &", nil, "", func(resp Response) {
		if resp.Type == ResponseTypeExit {
			exit = resp
		}
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("HandleExec() error = %v", err)
	}

	if elapsed >= time.Second {
		t.Fatalf("HandleExec() took %v, expected background command to return promptly", elapsed)
	}
	if exit.Type != ResponseTypeExit {
		t.Fatal("expected exit response")
	}
	if exit.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", exit.ExitCode)
	}
	if exit.Killed != nil && *exit.Killed {
		t.Fatal("expected background command wrapper to exit cleanly")
	}
}

func TestHandleExecPreservesStdoutForBackgroundCommand(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var stdout string
	var exit Response
	start := time.Now()
	err := HandleExec(ctx, "echo hello; sleep 30 &", nil, "", func(resp Response) {
		switch resp.Type {
		case ResponseTypeStdout:
			stdout += resp.Data
		case ResponseTypeExit:
			exit = resp
		}
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("HandleExec() error = %v", err)
	}

	if elapsed >= time.Second {
		t.Fatalf("HandleExec() took %v, expected background command to return promptly", elapsed)
	}
	if stdout != "hello\n" {
		t.Fatalf("expected stdout %q, got %q", "hello\n", stdout)
	}
	if exit.Type != ResponseTypeExit {
		t.Fatal("expected exit response")
	}
	if exit.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", exit.ExitCode)
	}
}

// runWithPipeOnFD3 runs command with fd 3 open on a named pipe, which its
// children inherit. It returns the exit event, and what was written to fd 3
// once every process of the command has closed it.
func runWithPipeOnFD3(t *testing.T, timeout time.Duration, command string) (exit Response, written string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "fd3")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	// The read blocks until the command has opened the pipe and closed it again.
	received := make(chan string, 1)
	go func() {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read fd 3: %v", err)
		}
		received <- string(data)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	err := HandleExec(ctx, "exec 3>"+shellQuote(path)+"; "+command, nil, "", func(resp Response) {
		if resp.Type == ResponseTypeExit {
			exit = resp
		}
	})
	if err != nil {
		t.Fatalf("HandleExec() error = %v", err)
	}

	select {
	case written = <-received:
	case <-time.After(10 * time.Second):
		t.Fatal("fd 3 was never opened, or a process of the command still holds it")
	}
	return exit, written
}

func TestHandleExecTimeoutKillsBackgroundChildren(t *testing.T) {
	t.Parallel()

	// The child writes "alive" only if it outlives the timeout. Its output is
	// redirected, so closing the output pipes cannot stop it.
	exit, written := runWithPipeOnFD3(t, 500*time.Millisecond,
		"(echo started >&3; sleep 2; echo alive >&3) >/dev/null 2>&1 & sleep 30")

	if written != "started\n" {
		t.Fatalf("expected the background child to start and be killed, it wrote %q", written)
	}
	if !*exit.TimedOut || !*exit.Killed || *exit.Success {
		t.Fatalf("expected timed_out and killed, got timed_out=%t killed=%t success=%t",
			*exit.TimedOut, *exit.Killed, *exit.Success)
	}
}

func TestHandleExecBackgroundChildSurvivesNormalExit(t *testing.T) {
	t.Parallel()

	commandsByName := map[string]string{
		"output redirected": "(sleep 1; echo alive >&3) >/dev/null 2>&1 &",
		"output held":       "(sleep 1; echo alive >&3) &",
	}
	for name, command := range commandsByName {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			exit, written := runWithPipeOnFD3(t, 10*time.Second, command)

			if written != "alive\n" {
				t.Fatalf("expected the background child to survive, it wrote %q", written)
			}
			if exit.ExitCode != 0 || *exit.Killed {
				t.Fatalf("expected a clean exit, got exit code %d killed=%t", exit.ExitCode, *exit.Killed)
			}
		})
	}
}

func TestHandleExecReportsOutputAndExitStatus(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		command  string
		stdout   string
		stderr   string
		exitCode int
		killed   bool
	}{
		{name: "exit code", command: "exit 3", exitCode: 3},
		{name: "death by signal", command: "kill -9 $$", exitCode: -1, killed: true},
		{name: "unfinished lines", command: "printf out; printf err >&2", stdout: "out\n", stderr: "err\n"},
		{name: "unfinished line held open by a child", command: "printf out; sleep 5 &", stdout: "out\n"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			var stdout, stderr string
			var exit Response
			err := HandleExec(ctx, testCase.command, nil, "", func(resp Response) {
				switch resp.Type {
				case ResponseTypeStdout:
					stdout += resp.Data
				case ResponseTypeStderr:
					stderr += resp.Data
				case ResponseTypeExit:
					exit = resp
				}
			})
			if err != nil {
				t.Fatalf("HandleExec() error = %v", err)
			}

			if stdout != testCase.stdout || stderr != testCase.stderr {
				t.Fatalf("got stdout %q stderr %q, want %q and %q", stdout, stderr, testCase.stdout, testCase.stderr)
			}
			if exit.ExitCode != testCase.exitCode || *exit.Success != (testCase.exitCode == 0) {
				t.Fatalf("got exit code %d success=%t, want exit code %d", exit.ExitCode, *exit.Success, testCase.exitCode)
			}
			if *exit.Killed != testCase.killed || *exit.TimedOut {
				t.Fatalf("got killed=%t timed_out=%t, want killed=%t", *exit.Killed, *exit.TimedOut, testCase.killed)
			}
		})
	}
}

// shellQuote wraps text in single quotes for /bin/sh, escaping any it contains.
func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// runCatFile writes content to a file and returns what HandleExec streams
// while it runs cat on that file, so the test controls the exact bytes.
func runCatFile(t *testing.T, content string, redirect string) (stdout string, stderr string, exit Response) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "output.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := HandleExec(ctx, "cat "+shellQuote(path)+redirect, nil, "", func(resp Response) {
		switch resp.Type {
		case ResponseTypeStdout:
			stdout += resp.Data
		case ResponseTypeStderr:
			stderr += resp.Data
		case ResponseTypeExit:
			exit = resp
		}
	})
	if err != nil {
		t.Fatalf("HandleExec() error = %v", err)
	}
	return stdout, stderr, exit
}

func TestHandleExecStreamsStdoutLineLongerThan64KiB(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("x", 200_000)
	stdout, _, exit := runCatFile(t, line+"\nafter\n", "")

	if stdout != line+"\nafter\n" {
		t.Fatalf("expected %d bytes of stdout, got %d", len(line)+7, len(stdout))
	}
	if exit.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d", exit.ExitCode)
	}
}

func TestHandleExecStreamsStderrLineLongerThan64KiB(t *testing.T) {
	t.Parallel()

	line := strings.Repeat("x", 200_000)
	_, stderr, _ := runCatFile(t, line+"\n", " >&2")

	if stderr != line+"\n" {
		t.Fatalf("expected %d bytes of stderr, got %d", len(line)+1, len(stderr))
	}
}

func TestHandleExecDeliversAllOutputWhileAChildHoldsIt(t *testing.T) {
	t.Parallel()

	var want strings.Builder
	for index := range 128 {
		fmt.Fprintf(&want, "%032767d\n", index) // 32 KiB lines, 4 MiB in total
	}

	path := filepath.Join(t.TempDir(), "output.txt")
	if err := os.WriteFile(path, []byte(want.String()), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var stdout strings.Builder
	stalled := false
	err := HandleExec(ctx, "cat "+shellQuote(path)+"; sleep 5 &", nil, "", func(resp Response) {
		if resp.Type != ResponseTypeStdout {
			return
		}
		stdout.WriteString(resp.Data)
		// Stall once near the end, so that the shell exits while output is
		// still in its pipe.
		if !stalled && stdout.Len() >= want.Len()-64*1024 {
			stalled = true
			time.Sleep(50 * time.Millisecond)
		}
	})
	if err != nil {
		t.Fatalf("HandleExec() error = %v", err)
	}

	if stdout.String() != want.String() {
		t.Fatalf("expected %d bytes of stdout, got %d", want.Len(), stdout.Len())
	}
}

func FuzzStreamLines(fuzz *testing.F) {
	fuzz.Add([]byte("hello\n"))
	fuzz.Add([]byte("hello\r\nworld\r\n"))
	fuzz.Add([]byte(strings.Repeat("x", 64*1024)))
	fuzz.Add([]byte("a" + strings.Repeat("é", 100_000) + "\n"))
	fuzz.Fuzz(func(t *testing.T, input []byte) {
		var joined []byte
		validChunks := true
		err := streamLines(bytes.NewReader(input), func(chunk string) {
			joined = append(joined, chunk...)
			validChunks = validChunks && utf8.ValidString(chunk)
		})
		if err != nil {
			t.Fatalf("streamLines() error = %v", err)
		}
		// ReadLine strips the carriage return of a CRLF line ending.
		want := bytes.ReplaceAll(input, []byte("\r\n"), []byte("\n"))
		if len(want) > 0 && want[len(want)-1] != '\n' {
			want = append(want, '\n')
		}
		if !bytes.Equal(joined, want) {
			t.Fatalf("chunks join to %d bytes that differ from the %d expected", len(joined), len(want))
		}
		if utf8.Valid(input) && !validChunks {
			t.Fatal("valid UTF-8 input came out with an invalid UTF-8 chunk")
		}
	})
}

func TestHandleExecEndsUnterminatedLineOnChunkBoundaryWithNewline(t *testing.T) {
	t.Parallel()

	// No trailing newline, and the line fills the read buffer exactly.
	line := strings.Repeat("x", 64*1024)
	stdout, _, _ := runCatFile(t, line, "")

	if stdout != line+"\n" {
		t.Fatalf("expected %d bytes ending in a newline, got %d", len(line)+1, len(stdout))
	}
}
