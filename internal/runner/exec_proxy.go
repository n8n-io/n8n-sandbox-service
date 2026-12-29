// Proxy the exec route of a sandbox to its daemon and stream the events back.
// When the daemon connection drops before the exit or error event, resume the
// stream from the last event seen.

package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

const (
	execMaxRetries       = 3
	execMaxJSONBodyBytes = 1 << 20 // 1 MiB
	execRetryBaseBackoff = 50 * time.Millisecond
)

var (
	errExecStreamRead  = errors.New("exec stream read failed")
	errExecStreamWrite = errors.New("exec stream write failed")
	errExecEventPrefix = errors.New("exec event prefix parse failed")
)

type execRequestBody struct {
	Command   string            `json:"command"`
	Env       map[string]string `json:"env,omitempty"`
	WorkDir   string            `json:"workdir,omitempty"`
	TimeoutMs int64             `json:"timeout_ms,omitempty"`
	ExecID    string            `json:"exec_id,omitempty"`
}

type ndjsonEvent struct {
	Seq  *uint64 `json:"seq,omitempty"`
	Type string  `json:"type"`
}

func isTerminalEvent(typ string) bool {
	return typ == "exit" || typ == "error"
}

// ExecProxyHandler returns a handler that proxies POST /sandboxes/{id}/executions
// to the sandbox daemon with automatic mid-stream retry. If the daemon connection
// drops before a terminal event, the handler resumes via the daemon's
// GET /executions/{exec_id}?follow=true&after=<seq> endpoint. We have seen
// connection drops in load tests, and this retrying here mitigates it.
func ExecProxyHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.HandlerFunc {
	client := &http.Client{Transport: daemonTransport(rt), CheckRedirect: runnerruntime.RefuseRedirect}

	return func(writer http.ResponseWriter, request *http.Request) {
		// The body is checked before the sandbox is resolved, so a request that
		// is refused anyway never wakes a stopped sandbox.
		body, ok := readAndParseRequestBody(writer, request)
		if !ok {
			return
		}
		// An execution outlives its stream, so timeout_ms is the only bound on
		// how long its process, and every follow stream on it, can last.
		if limit := cfg.MaxExecTimeout; limit > 0 && body.TimeoutMs > limit.Milliseconds() {
			writeError(writer, http.StatusBadRequest, fmt.Sprintf("timeout_ms must not exceed %d", limit.Milliseconds()))
			return
		}

		daemonBaseURL, ok := resolveDaemonURL(writer, request, rt, rec, nil)
		if !ok {
			return
		}
		// Every resume goes to this URL, so it keeps the headers of this snapshot too.
		endpointHeaders := findEndpointHeaders(rt, request.PathValue("id"), daemonBaseURL)

		if body.ExecID == "" {
			body.ExecID = uuid.New().String()
		}
		execID := body.ExecID

		encoded, err := json.Marshal(body)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to encode request body", err)
			return
		}

		daemonURL := daemonBaseURL + "/executions"
		upReq, err := http.NewRequestWithContext(request.Context(), http.MethodPost, daemonURL, bytes.NewReader(encoded))
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to create upstream request", err)
			return
		}
		upReq.Header.Set("Content-Type", "application/json")
		setEndpointRequestHeaders(upReq.Header, endpointHeaders)

		upResp, err := client.Do(upReq)
		if err != nil {
			logDaemonUnreachable(request, "exec proxy", err)
			if sandboxLost(request, rt) {
				writeSandboxNotFound(writer)
				return
			}
			writeError(writer, http.StatusServiceUnavailable, "daemon temporarily unavailable")
			return
		}
		defer upResp.Body.Close()

		if daemonRedirected(request, upResp, "exec proxy") {
			writeError(writer, http.StatusBadGateway, errDaemonRedirect.Error())
			return
		}
		if upResp.StatusCode == http.StatusUnauthorized {
			slog.WarnContext(request.Context(), "exec proxy: daemon refused the endpoint's headers", "sandbox_id", request.PathValue("id"))
			writeError(writer, http.StatusBadGateway, errDaemonUnauthorized.Error())
			return
		}
		if upResp.StatusCode != http.StatusOK {
			writer.Header().Set("Content-Type", upResp.Header.Get("Content-Type"))
			writer.WriteHeader(upResp.StatusCode)
			_, _ = io.Copy(writer, upResp.Body)
			return
		}

		writer.Header().Set("Content-Type", "application/x-ndjson")
		writer.Header().Set("Cache-Control", "no-cache")
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		writer.Header().Set("X-Exec-Id", execID)
		writer.WriteHeader(http.StatusOK)

		flusher, _ := writer.(http.Flusher)
		flush := func() {
			if flusher != nil {
				flusher.Flush()
			}
		}
		flush()

		var lastSeq *uint64
		completed, streamErr := streamNDJSON(upResp.Body, writer, flush, &lastSeq)
		if completed {
			return
		}
		upResp.Body.Close()
		if !shouldRetryStreamError(request, execID, 0, streamErr, lastSeq) {
			return
		}

		for attempt := range execMaxRetries {
			backoff := execRetryBaseBackoff << attempt // 50ms, 100ms, 200ms for attempts 0 to 2
			select {
			case <-request.Context().Done():
				return
			case <-time.After(backoff):
			}

			resumeURL := fmt.Sprintf("%s/executions/%s?follow=true", daemonBaseURL, execID)
			if lastSeq != nil {
				resumeURL += fmt.Sprintf("&after=%d", *lastSeq)
			}
			resumeReq, err := http.NewRequestWithContext(request.Context(), http.MethodGet, resumeURL, nil)
			if err != nil {
				slog.Warn("exec proxy: failed to build resume request", "exec_id", execID, "err", err)
				continue
			}

			setEndpointRequestHeaders(resumeReq.Header, endpointHeaders)

			resumeResp, err := client.Do(resumeReq)
			if err != nil {
				slog.Warn("exec proxy: resume request failed", "exec_id", execID, "attempt", attempt+1, "err", err)
				continue
			}

			if resumeResp.StatusCode != http.StatusOK {
				resumeResp.Body.Close()
				slog.Warn("exec proxy: resume returned non-200", "exec_id", execID, "attempt", attempt+1, "status", resumeResp.StatusCode)
				continue
			}

			completed, streamErr = streamNDJSON(resumeResp.Body, writer, flush, &lastSeq)
			resumeResp.Body.Close()
			if completed {
				return
			}
			if !shouldRetryStreamError(request, execID, attempt+1, streamErr, lastSeq) {
				return
			}
		}

		slog.Error("exec proxy: retries exhausted", "exec_id", execID, "last_seq", lastSeqValue(lastSeq), "err", streamErr)
	}
}

func readAndParseRequestBody(writer http.ResponseWriter, request *http.Request) (execRequestBody, bool) {
	rawBody, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, execMaxJSONBodyBytes))
	if err != nil {
		if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeError(writer, http.StatusBadRequest, "failed to read request body: "+maxBytesErr.Error())
		} else {
			writeError(writer, http.StatusBadRequest, "failed to read request body")
		}
		return execRequestBody{}, false
	}

	var body execRequestBody
	if err := json.Unmarshal(rawBody, &body); err != nil {
		writeError(writer, http.StatusBadRequest, "invalid request body: "+err.Error())
		return execRequestBody{}, false
	}
	return body, true
}

func shouldRetryStreamError(request *http.Request, execID string, attempt int, err error, lastSeq *uint64) bool {
	if err == nil || request.Context().Err() != nil {
		return false
	}
	if !errors.Is(err, errExecStreamRead) {
		slog.Warn("exec proxy: stream failed without retry", "exec_id", execID, "attempt", attempt, "last_seq", lastSeqValue(lastSeq), "err", err)
		return false
	}

	slog.Warn("exec proxy: daemon stream interrupted; retrying", "exec_id", execID, "attempt", attempt, "last_seq", lastSeqValue(lastSeq), "err", err)
	return true
}

func lastSeqValue(seq *uint64) any {
	if seq == nil {
		return nil
	}
	return *seq
}

// streamNDJSON reads NDJSON lines from src and writes them to dst, flushing
// after each line. It updates lastSeq with the highest sequence number seen
// and returns true if a terminal event (exit or error) was forwarded.
func streamNDJSON(src io.Reader, dst io.Writer, flush func(), lastSeq **uint64) (bool, error) {
	reader := bufio.NewReader(src)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return false, fmt.Errorf("%w: %w", errExecStreamRead, err)
		}

		seq, typ, err := execEventPrefix(line)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errExecEventPrefix, err)
		}
		*lastSeq = &seq

		if _, err := dst.Write(line); err != nil {
			return false, fmt.Errorf("%w: %w", errExecStreamWrite, err)
		}
		flush()

		if isTerminalEvent(typ) {
			return true, nil
		}
	}
}

func execEventPrefix(line []byte) (uint64, string, error) {
	// The daemon marshals exec events with seq and type first, so the proxy can
	// track resume state without JSON-decoding every streamed event.
	const seqPrefix = `{"seq":`
	if !bytes.HasPrefix(line, []byte(seqPrefix)) {
		return 0, "", fmt.Errorf("missing %q prefix", seqPrefix)
	}

	rest := line[len(seqPrefix):]
	comma := bytes.IndexByte(rest, ',')
	if comma <= 0 {
		return 0, "", errors.New("missing seq terminator")
	}

	seq, err := strconv.ParseUint(string(rest[:comma]), 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("parse seq: %w", err)
	}

	const typePrefix = `,"type":"`
	rest = rest[comma:]
	if !bytes.HasPrefix(rest, []byte(typePrefix)) {
		return seq, "", fmt.Errorf("missing %q after seq", typePrefix)
	}

	rest = rest[len(typePrefix):]
	end := bytes.IndexByte(rest, '"')
	if end < 0 {
		return seq, "", errors.New("unterminated type field")
	}
	return seq, string(rest[:end]), nil
}
