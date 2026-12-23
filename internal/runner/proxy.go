// Hold the reverse proxies from the runner to the daemon of a sandbox. They
// wake a stopped sandbox, except the execution and task deletes, which answer
// for a stopped one themselves. All refuse redirects from the daemon.

package runner

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/n8n-io/sandbox-service/internal/codetask"
	"github.com/n8n-io/sandbox-service/internal/metrics"
	"github.com/n8n-io/sandbox-service/internal/runner/config"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/sandboxproxy"
)

// errDaemonRedirect marks a 3xx from the daemon, which the proxies answer with
// 502 rather than relay; see runnerruntime.RefuseRedirect.
var errDaemonRedirect = errors.New("daemon returned a redirect")

// errDaemonUnauthorized marks a 401 from the daemon, which the proxies answer
// with 502: the caller's API key is fine, the headers of the daemon's endpoint
// are not. A gateway in front of the daemon refuses them.
var errDaemonUnauthorized = errors.New("daemon refused the endpoint's headers")

type proxyContextKey struct{}

type proxyTarget struct {
	url  *url.URL
	path string
	// endpointHeaders were read for url, and go with it.
	endpointHeaders map[string]string
}

// ProxyHandler returns a handler that reverse-proxies requests to the sandbox daemon.
func ProxyHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.HandlerFunc {
	return proxyHandler(rt, cfg, rec, noBodyCap, nil)
}

// UploadProxyHandler is like ProxyHandler but enforces cfg.MaxFileBytes on the request body.
func UploadProxyHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.HandlerFunc {
	return proxyHandler(rt, cfg, rec, cfg.MaxFileBytes, nil)
}

// TaskProxyHandler serves POST /sandboxes/{id}/tasks of code sandboxes: it
// streams the multipart upload to the daemon and its NDJSON events back,
// with the body capped at cfg.MaxTaskInputBytes plus room for the spec and
// the multipart headers. A daemon refusal reaches the client while the
// client is still uploading.
func TaskProxyHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.HandlerFunc {
	proxy := proxyHandler(rt, cfg, rec, codetask.MaxBodyBytes(cfg.MaxTaskInputBytes), nil)
	return func(writer http.ResponseWriter, request *http.Request) {
		early := sandboxproxy.StartEarlyReply(writer, request)
		proxy(writer, request.WithContext(sandboxproxy.WithEarlyReply(request.Context(), early)))
	}
}

// deleteExecutionTimeout bounds an execution DELETE. The daemon answers one at
// once when it is healthy; without a bound, a guest that starves its daemon
// would let each DELETE hold its request slot for as long as the client waits.
var deleteExecutionTimeout = 10 * time.Second

// DeleteExecutionHandler serves DELETE /sandboxes/{id}/executions/{exec_id}, the
// one sandbox route that answers without waking: a stopped or crashed sandbox has
// already lost the execution, so the delete gets 204 (writeExecutionGone) and does
// not spend the one-shot 409 restart report. Rationale in docs/API.md under DELETE /sandboxes/{id}/executions/{exec_id}.
func DeleteExecutionHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.HandlerFunc {
	return deleteHandler(rt, cfg, rec, writeExecutionGone)
}

// DeleteTaskHandler serves DELETE /sandboxes/{id}/tasks/{task_id} of code
// sandboxes. Like DeleteExecutionHandler, it does not wake the sandbox: a
// stopped sandbox has no running task, so the runner answers 404 itself.
func DeleteTaskHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder) http.HandlerFunc {
	return deleteHandler(rt, cfg, rec, writeTaskNotRunning)
}

func deleteHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder, notRunning func(http.ResponseWriter)) http.HandlerFunc {
	proxy := proxyHandler(rt, cfg, rec, noBodyCap, notRunning)
	return func(writer http.ResponseWriter, request *http.Request) {
		ctx, cancel := context.WithTimeout(request.Context(), deleteExecutionTimeout)
		defer cancel()
		proxy(writer, request.WithContext(ctx))
	}
}

// noBodyCap is the maxBody of a route whose body proxyHandler leaves uncapped.
const noBodyCap = -1

// maxBody caps the request body; noBodyCap leaves it uncapped, and 0 refuses
// any body. A nil notRunning starts a sandbox that is not running for the
// request. Otherwise notRunning answers the request without starting it. Only
// the delete handlers set it; see DeleteExecutionHandler for why.
func proxyHandler(rt runnerruntime.Runtime, cfg *config.Config, rec *metrics.RunnerRecorder, maxBody int64, notRunning func(http.ResponseWriter)) http.HandlerFunc {
	proxy := &httputil.ReverseProxy{
		Transport: daemonTransport(rt),
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Of the incoming headers the daemon gets Content-Type alone: never the
			// fleet X-Api-Key the API sends, nor an Authorization a caller set, nor
			// anything else. The headers of its endpoint, if any, are added below.
			pr.Out.Header = http.Header{}
			pr.Out.Trailer = nil
			if ct := pr.In.Header.Get("Content-Type"); ct != "" {
				pr.Out.Header.Set("Content-Type", ct)
			}

			// Comma-ok assertion: the context key is missing when
			// httputil.ReverseProxy replays Rewrite on a internally-constructed
			// request (e.g. 100-continue handshake, connection-level retry after
			// an idle-connection reset). Bail out so the request fails at the
			// transport layer and is handled by ErrorHandler instead of panicking.
			pt, ok := pr.In.Context().Value(proxyContextKey{}).(*proxyTarget)
			if !ok || pt == nil {
				return
			}
			setEndpointRequestHeaders(pr.Out.Header, pt.endpointHeaders)
			pr.SetURL(pt.url)
			// The base URL of a remote runtime's daemon can have a path prefix.
			pr.Out.URL.Path = strings.TrimSuffix(pt.url.Path, "/") + pt.path
			pr.Out.URL.RawPath = ""
			if pt.url.RawPath != "" {
				// Keep an escaped prefix such as %2F.
				pr.Out.URL.RawPath = strings.TrimSuffix(pt.url.RawPath, "/") + (&url.URL{Path: pt.path}).EscapedPath()
			}
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
		},
		ModifyResponse: func(resp *http.Response) error {
			if early := sandboxproxy.EarlyReplyFrom(resp.Request.Context()); early != nil && resp.StatusCode >= 300 {
				early.RefuseResponse(resp)
			}
			if daemonRedirected(resp.Request, resp, "proxy") {
				return errDaemonRedirect
			}
			if resp.StatusCode == http.StatusUnauthorized {
				return errDaemonUnauthorized
			}
			sandboxproxy.StripSignals(resp.Header)
			return nil
		},
		FlushInterval: -1,
		ErrorHandler: func(writer http.ResponseWriter, request *http.Request, err error) {
			if early := sandboxproxy.EarlyReplyFrom(request.Context()); early != nil {
				early.Refuse()
				defer early.StopReading()
			}
			if errors.Is(err, errDaemonUnauthorized) {
				slog.WarnContext(request.Context(), "proxy: daemon refused the endpoint's headers", "sandbox_id", request.PathValue("id"))
			}
			if errors.Is(err, errDaemonRedirect) || errors.Is(err, errDaemonUnauthorized) {
				writeError(writer, http.StatusBadGateway, err.Error())
				return
			}
			if maxBytesErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
				writeError(writer, http.StatusBadRequest, "failed to read request body: "+maxBytesErr.Error())
				return
			}
			if strings.Contains(err.Error(), "request body too large") {
				writeError(writer, http.StatusBadRequest, "failed to read request body: http: request body too large")
				return
			}
			logDaemonUnreachable(request, "proxy", err)
			if sandboxLost(request, rt) {
				writeSandboxNotFound(writer)
				return
			}
			writeError(writer, http.StatusServiceUnavailable, "daemon temporarily unavailable")
		},
	}

	return func(writer http.ResponseWriter, request *http.Request) {
		daemonBaseURL, ok := resolveDaemonURL(writer, request, rt, rec, notRunning)
		if !ok {
			return
		}
		endpointHeaders := findEndpointHeaders(rt, request.PathValue("id"), daemonBaseURL)

		target, err := url.Parse(daemonBaseURL)
		if err != nil {
			writeInternalError(writer, request, http.StatusInternalServerError, "invalid daemon url", err)
			return
		}

		if maxBody != noBodyCap {
			request.Body = http.MaxBytesReader(writer, request.Body, maxBody)
		}

		// Strip /sandboxes/{id} prefix to get the daemon path.
		id := request.PathValue("id")
		prefix := "/sandboxes/" + id
		daemonPath := strings.TrimPrefix(request.URL.Path, prefix)
		if daemonPath == "" {
			daemonPath = "/"
		}

		ctx := context.WithValue(request.Context(), proxyContextKey{}, &proxyTarget{
			url:             target,
			path:            daemonPath,
			endpointHeaders: endpointHeaders,
		})
		proxy.ServeHTTP(writer, request.WithContext(ctx))
	}
}

// isForbiddenEndpointHeader reports whether a runtime may not set the header: the
// runner owns Host and the body headers, and hop-by-hop headers do not cross a
// proxy.
func isForbiddenEndpointHeader(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case "host", "content-type", "content-length",
		"connection", "keep-alive", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	}
	return strings.HasPrefix(lower, "proxy-")
}

// findEndpointHeaders reads the extra headers of the endpoint at daemonBaseURL, if
// the runtime has them. A request reads them once, right after it resolves the
// URL, and uses both for its whole life: the runtime replaces an endpoint on each
// wake, and the headers of a newer endpoint must not reach an older URL.
func findEndpointHeaders(rt runnerruntime.Runtime, sandboxID, daemonBaseURL string) map[string]string {
	if provider, ok := rt.(runnerruntime.EndpointHeaderProvider); ok {
		return provider.FindEndpointHeaders(sandboxID, daemonBaseURL)
	}
	return nil
}

// daemonTransport returns the transport for the HTTP calls to the daemons of rt:
// the one of the runtime, if it has its own, and NoProxyTransport otherwise.
func daemonTransport(rt runnerruntime.Runtime) http.RoundTripper {
	if provider, ok := rt.(runnerruntime.DaemonTransportProvider); ok {
		if transport := provider.DaemonTransport(); transport != nil {
			return transport
		}
	}
	return runnerruntime.NoProxyTransport
}

// setEndpointRequestHeaders adds the headers that findEndpointHeaders returned,
// except the ones that EndpointHeaderProvider forbids.
func setEndpointRequestHeaders(header http.Header, endpointHeaders map[string]string) {
	for name, value := range endpointHeaders {
		if !isForbiddenEndpointHeader(name) {
			header.Set(name, value)
		}
	}
}

// logDaemonUnreachable records why a request the runtime considered proxyable
// still failed to reach the guest daemon, since the 503 it turns into carries no
// detail. It logs under the request's context so the line joins the runner's
// request event on trace id, and with the sandbox id, which the runtime's own
// diagnostics key on. A client that has already gone is not a daemon that could
// not be reached, so that case is left out rather than counted as an incident.
func logDaemonUnreachable(request *http.Request, component string, err error) {
	if request.Context().Err() != nil {
		return
	}
	slog.WarnContext(request.Context(), component+": daemon request failed", "sandbox_id", request.PathValue("id"), "err", err)
}

// sandboxLost asks the runtime whether a sandbox with an unreachable daemon
// still exists. A runtime whose sandboxes live on a platform reports one that
// the platform lost as not found, so the client gets 404 and creates it again.
func sandboxLost(request *http.Request, rt runnerruntime.Runtime) bool {
	if request.Context().Err() != nil {
		return false
	}
	_, err := rt.GetSandboxInfo(request.Context(), request.PathValue("id"))
	return errors.Is(err, runnerruntime.ErrSandboxNotFound)
}

// daemonRedirected reports whether the daemon answered request with a 3xx, and logs
// it when it did. The daemon chooses the Location, so only a prefix is logged.
func daemonRedirected(request *http.Request, resp *http.Response, component string) bool {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return false
	}
	loc := resp.Header.Get("Location")
	if len(loc) > 200 {
		loc = loc[:200]
	}
	slog.WarnContext(request.Context(), component+": daemon returned a redirect", "sandbox_id", request.PathValue("id"), "status", resp.StatusCode, "location", loc)
	return true
}

// resolveDaemonURL validates the sandbox ID, looks up the daemon URL, and
// wakes the sandbox if necessary. On error it writes an HTTP response and
// returns ("", false).
//
// A non-nil notRunning is for a route that must not start a stopped sandbox. It answers the
// request here rather than leaving the caller to check first and proxy after: the
// lookup below can be a docker ps and inspect (Docker runtime), so a caller that decided on its own
// lookup and then reached a handler that repeats it leaves a window a crash fits
// inside — one wide enough to have failed in CI. One lookup, one decision.
func resolveDaemonURL(writer http.ResponseWriter, request *http.Request, rt runnerruntime.Runtime, rec *metrics.RunnerRecorder, notRunning func(http.ResponseWriter)) (string, bool) {
	id := request.PathValue("id")
	if !isValidID(id) {
		writeError(writer, http.StatusBadRequest, "invalid sandbox id")
		return "", false
	}

	daemonBaseURL, err := rt.DaemonURL(request.Context(), id)
	if err != nil && errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
		if notRunning != nil {
			notRunning(writer)
			return "", false
		}
		wakeStart := time.Now()
		wake, wakeErr := rt.EnsureSandboxRunning(request.Context(), id)
		if rec != nil {
			// Under the operation the wake actually was, so a cold boot's latency does
			// not land in the wake percentiles and the totals agree with the per-step
			// timings the runtime records under the same label.
			op := metrics.OpEnsureRunning
			if wake.Recovered {
				op = metrics.OpRecover
			}
			rec.ObserveContainerOp(op, wakeErr == nil, time.Since(wakeStart))
		}
		if wakeErr != nil {
			if errors.Is(wakeErr, runnerruntime.ErrSandboxNotFound) {
				writeSandboxNotFound(writer)
			} else {
				writeInternalError(writer, request, http.StatusServiceUnavailable, "sandbox start failed", wakeErr)
			}
			return "", false
		}
		// Recover first, then refuse. The sandbox is up by the time this runs, so the
		// client's retry succeeds deterministically; proxying instead would hand back a
		// healthy-looking sandbox whose processes are gone and leave the client to
		// discover that as a bug in its own code. Every request coalesced into this one
		// recovery lands here, so a burst after a crash tells all of them, once.
		if wake.Recovered {
			writeSandboxRestarted(writer)
			return "", false
		}
		daemonBaseURL, err = rt.DaemonURL(request.Context(), id)
	}
	if err != nil {
		if errors.Is(err, runnerruntime.ErrSandboxNotFound) {
			writeSandboxNotFound(writer)
		} else if errors.Is(err, runnerruntime.ErrSandboxNotRunning) {
			writeError(writer, http.StatusBadGateway, runnerruntime.ErrSandboxNotRunning.Error())
		} else if errors.Is(err, runnerruntime.ErrSandboxNetworkUnavailable) {
			slog.Log(request.Context(), failureLevel(request, slog.LevelWarn), "sandbox temporarily unavailable", "sandbox_id", id, "error", err)
			writeError(writer, http.StatusServiceUnavailable, "sandbox temporarily unavailable")
		} else {
			writeInternalError(writer, request, http.StatusInternalServerError, "failed to find the sandbox daemon", err)
		}
		return "", false
	}

	return daemonBaseURL, true
}
