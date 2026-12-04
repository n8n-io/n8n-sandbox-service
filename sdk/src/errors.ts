/**
 * Error thrown when the sandbox service returns a failed response.
 * `status` is the HTTP status, or 0 for transport errors.
 */
export class SandboxServiceError extends Error {
  /**
   * Creates a sandbox service error with HTTP status, and the optional API error code
   * and machine-readable `reason` from the response body.
   */
  constructor(
    message: string,
    readonly status: number,
    readonly code?: number,
    readonly reason?: string,
    readonly retryAfterMs?: number,
  ) {
    super(message);
    this.name = "SandboxServiceError";
  }
}

/**
 * Error thrown when a request got no complete response within the `requestTimeoutMs`
 * of the client. `status` is 0, so it is retried like a transport error.
 */
export class RequestTimeoutError extends SandboxServiceError {
  constructor(readonly timeoutMs: number) {
    super("Sandbox service request timed out", 0);
    this.name = "RequestTimeoutError";
  }
}

/**
 * Error thrown when the sandbox's guest crashed while the request was in flight and
 * the service restarted it (HTTP 409 `sandbox_restarted`).
 *
 * The sandbox is running again and its files are intact, so retry the request once.
 * Everything that was in memory is gone: background processes, unflushed writes, and
 * completed executions (`resumeExecution` returns not-found for them). Never retried
 * automatically; see README "Sandbox restarts".
 */
export class SandboxCrashedError extends SandboxServiceError {
  constructor(message: string, code?: number, reason?: string) {
    super(message, 409, code, reason);
    this.name = "SandboxCrashedError";
  }
}

/**
 * Error thrown by `createSandbox` when the sandbox does not have the requested egress
 * mode. The sandbox exists; `sandboxId` lets the caller delete it.
 */
export class EgressMismatchError extends Error {
  constructor(
    readonly sandboxId: string,
    readonly requested: string,
    readonly actual: string,
  ) {
    super(`Sandbox ${sandboxId} has egress "${actual}", requested "${requested}"`);
    this.name = "EgressMismatchError";
  }
}

/**
 * Error thrown when an invalid stream event is encountered, such as when a truncated
 * JSON record is encountered. This might indicate a transient connectivity issue with
 * the stream.
 */
export class InvalidStreamEventError extends Error {
  readonly line: string;

  constructor(line: string, cause?: unknown) {
    super(`Invalid stream event encountered`, {
      cause,
    });

    this.name = "InvalidStreamEventError";
    this.line = line;
  }
}

/** Set on the response of a request refused because the sandbox was restarted. */
const SANDBOX_RESTARTED_HEADER = "x-sandbox-restarted";

/** Body field carrying the same signal, for hops that rewrite headers. */
const SANDBOX_RESTARTED_REASON = "sandbox_restarted";

/**
 * Normalizes a sandbox service error response into a typed error instance.
 */
export function createErrorFromResponse(
  status: number,
  data: unknown,
  headers?: unknown,
): SandboxServiceError {
  let message =
    typeof data === "string" && data.length > 0
      ? data
      : `Sandbox service request failed with status ${status}`;
  let code: number | undefined;
  let reason: string | undefined;

  if (isRecord(data) && typeof data.error === "string") {
    message = data.error;
    code = typeof data.code === "number" ? data.code : undefined;
    reason = typeof data.reason === "string" ? data.reason : undefined;
  }

  if (isSandboxRestarted(status, data, headers)) {
    return new SandboxCrashedError(message, code, reason);
  }

  return new SandboxServiceError(
    message,
    status,
    code,
    reason,
    parseRetryAfterMs(headerValue(headers, "retry-after")),
  );
}

/** Parses an HTTP `Retry-After` header (delay-seconds or HTTP-date) into milliseconds. */
function parseRetryAfterMs(value: string | undefined): number | undefined {
  if (value === undefined) return undefined;
  const trimmed = value.trim();
  if (/^\d+$/.test(trimmed)) {
    const delayMs = Number(trimmed) * 1000;
    return Number.isFinite(delayMs) ? delayMs : undefined;
  }
  const timestampMs = Date.parse(trimmed);
  if (Number.isNaN(timestampMs)) return undefined;
  return Math.max(0, timestampMs - Date.now());
}

/**
 * The header is checked first because it is the one channel that survives every hop
 * unchanged; the body field is the fallback, since error bodies are reshaped as they
 * pass from runner to API.
 */
function isSandboxRestarted(status: number, data: unknown, headers: unknown): boolean {
  if (status !== 409) return false;
  if (headerValue(headers, SANDBOX_RESTARTED_HEADER) === "1") return true;

  return isRecord(data) && data.reason === SANDBOX_RESTARTED_REASON;
}

/** Narrows an unknown decoded body or header bag to something readable by key. */
function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

function headerValue(headers: unknown, name: string): string | undefined {
  if (!isRecord(headers)) return undefined;

  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() !== name) continue;
    if (typeof value === "string") return value;
    if (Array.isArray(value) && typeof value[0] === "string") return value[0];
    return undefined;
  }

  return undefined;
}
