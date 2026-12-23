// Run one command with /bin/sh and stream its output as events. Kill the
// process group when the context ends.

package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"syscall"
	"time"
	"unicode/utf8"
)

// streamChunkBytes is the read buffer size for stdout and stderr. A line longer
// than this is sent as several events of about this size, which clients join
// back together.
const streamChunkBytes = 64 * 1024

// HandleExec runs a command inside workdir with the given environment. The
// command is always executed via /bin/sh -c so that shell features like tilde
// expansion, pipes, and redirects work consistently.
//
// It streams stdout and stderr lines to callback as Response messages (see
// streamLines for lines longer than streamChunkBytes), and sends
// a final "exit" response with metadata (success, execution_time_ms, timed_out, killed).
//
// If ctx is cancelled, the entire process group is killed before returning.
func HandleExec(ctx context.Context, command string, env []string, workdir string, callback func(Response)) error {
	const pipeDrainGrace = 250 * time.Millisecond

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command) //nolint:gosec // Running the client's command is the daemon's purpose; it runs as the sandbox user (see commandSysProcAttr).

	// Start with sensible defaults so common tools work out of the box, then
	// layer caller-supplied env vars on top (later values win).
	//
	// This replaces the environment rather than extending it, so it is the only
	// one a user command sees on either runtime: image ENV and the runner's
	// --env reach the daemon, not the commands it runs.
	//
	// The first two PATH entries are the install roots a sandbox without root
	// can write: the prebuilt venv for pip, and ~/.npm-global for a global npm
	// install.
	cmd.Env = append([]string{
		"HOME=/home/user",
		"PATH=/home/user/venv/bin:/home/user/.npm-global/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}, env...)

	if workdir != "" {
		cmd.Dir = workdir
	}

	// Put the child in its own process group so we can kill the whole tree.
	// The daemon drops to the sandbox user before it serves executions; the
	// credential fallback keeps direct root-started guests safe too.
	cmd.SysProcAttr = commandSysProcAttr()

	// Kill the entire process group when ctx is cancelled.
	cmd.Cancel = func() error {
		pgid := cmd.Process.Pid // Setpgid: true → pgid == pid
		err := syscall.Kill(-pgid, syscall.SIGKILL)
		if err != nil {
			slog.Warn("kill process group", "pgid", pgid, "err", err)
		}
		if errors.Is(err, syscall.ESRCH) {
			// The shell can still run outside the group. If Wait has reaped it,
			// Kill returns os.ErrProcessDone, which Wait does not report.
			return cmd.Process.Kill()
		}
		return err
	}

	// When the shell exits or ctx ends, stdout/stderr get a brief window to
	// drain. Then Wait closes the pipes, which background children would
	// otherwise keep open indefinitely.
	cmd.WaitDelay = pipeDrainGrace

	stdoutReader, stdoutWriter := io.Pipe()
	stderrReader, stderrWriter := io.Pipe()
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	startTime := time.Now()

	slog.Info("exec start", "command", command, "workdir", workdir)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start command: %w", err)
	}

	// Stream stdout.
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		err := streamLines(stdoutReader, func(data string) {
			callback(Response{Type: ResponseTypeStdout, Data: data})
		})
		if err != nil {
			slog.Warn("read stdout", "err", err)
		}
	}()

	// Stream stderr.
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		err := streamLines(stderrReader, func(data string) {
			callback(Response{Type: ResponseTypeStderr, Data: data})
		})
		if err != nil {
			slog.Warn("read stderr", "err", err)
		}
	}()

	// These errors are not failures of the wait: an ExitError is the result of
	// the command, ErrWaitDelay says that Wait closed the output before its
	// end, and the ctx error says that ctx ended as the shell exited.
	var exitErr *exec.ExitError
	if err := cmd.Wait(); err != nil && !errors.As(err, &exitErr) &&
		!errors.Is(err, exec.ErrWaitDelay) && !errors.Is(err, ctx.Err()) {
		slog.Warn("wait for command", "err", err)
	}

	// Wait no longer writes to the streams, so end them.
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	<-stdoutDone
	<-stderrDone

	executionTimeMs := time.Since(startTime).Milliseconds()

	exitCode := 0
	timedOut := false
	killed := false

	if processState := cmd.ProcessState; processState != nil {
		exitCode = processState.ExitCode()
		if status, ok := processState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			killed = true
		}
	} else {
		// Wait could not reap the shell, so there is no exit status.
		exitCode = -1
		killed = true
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		timedOut = true
		killed = true
	}

	success := exitCode == 0

	slog.Info("exec done",
		"command", command,
		"exit_code", exitCode,
		"duration_ms", executionTimeMs,
		"timed_out", timedOut,
		"killed", killed,
	)

	callback(Response{
		Type:            ResponseTypeExit,
		ExitCode:        exitCode,
		Success:         &success,
		ExecutionTimeMs: executionTimeMs,
		TimedOut:        &timedOut,
		Killed:          &killed,
	})
	return nil
}

// streamLines sends each line from source to emit, with a trailing newline. A line
// longer than streamChunkBytes goes out in several chunks, so no output is
// dropped and memory stays bounded.
func streamLines(source io.Reader, emit func(string)) error {
	reader := bufio.NewReaderSize(source, streamChunkBytes)
	var carry []byte
	// midLine is true once part of the current line has been emitted.
	midLine := false
	for {
		chunk, isPrefix, err := reader.ReadLine()
		if err != nil {
			if len(carry) > 0 || midLine {
				emit(string(carry) + "\n")
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		// ReadLine reuses its buffer, so append copies chunk into carry.
		data := append(carry, chunk...)
		if !isPrefix {
			carry = nil
			midLine = false
			emit(string(data) + "\n")
			continue
		}

		// Hold back a split UTF-8 character: JSON encoding would replace
		// each half of it with U+FFFD.
		cut := incompleteRuneStart(data)
		carry = append([]byte(nil), data[cut:]...)
		if cut > 0 {
			emit(string(data[:cut]))
			midLine = true
		}
	}
}

// incompleteRuneStart returns the index where an incomplete UTF-8 character at
// the end of buffer starts, or len(buffer) if buffer ends with a complete character.
func incompleteRuneStart(buffer []byte) int {
	for index := len(buffer) - 1; index >= 0 && index >= len(buffer)-utf8.UTFMax; index-- {
		if !utf8.RuneStart(buffer[index]) {
			continue
		}
		if utf8.FullRune(buffer[index:]) {
			return len(buffer)
		}
		return index
	}
	return len(buffer)
}
