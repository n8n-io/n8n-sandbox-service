import { randomUUID } from "node:crypto";
import { delay } from "./delay";
import { SandboxServiceError, InvalidStreamEventError } from "./errors";
import { ExecStreamConsumer } from "./exec-stream-consumer";
import type { HttpClient } from "./http";
import type { ExecRequest, ExecResult, RequestOptions } from "./types";

const MAX_RESUME_RETRIES = 10;
const RESUME_DELAY_MS = 250;
const TRANSIENT_ERROR_CODES = new Set([
  "ECONNRESET",
  "ECONNREFUSED",
  "EPIPE",
  "ETIMEDOUT",
  "ECONNABORTED",
  "ERR_STREAM_PREMATURE_CLOSE",
]);

/** The abort signal of a request. `signal` wins over the deprecated `abortSignal`. */
function toAbortSignal(request: ExecRequest): AbortSignal | undefined {
  return request.signal ?? request.abortSignal;
}

export async function exec(
  http: HttpClient,
  id: string,
  request: ExecRequest,
): Promise<ExecResult> {
  const execId = randomUUID();
  const signal = toAbortSignal(request);
  const consumer = new ExecStreamConsumer(request.onStdout, request.onStderr);
  let retries = 0;
  // Whether a POST may have reached the sandbox: one returned a stream, or failed without
  // showing how far it got. A 429 only proves that the refused request started nothing.
  let mayHaveStarted = false;

  const onError = async (error: unknown) => {
    if (signal?.aborted) {
      await deleteExecution(http, id, execId).catch(() => {});
      throw toAbortError(error, signal);
    }
    if (consumer.isDone) return;
    if (!isTransientError(error)) throw error;
    if (++retries > MAX_RESUME_RETRIES) throw error;
    await delay(RESUME_DELAY_MS, signal);
  };

  // For when retries on a 429 run out: if the command may be running, cancel it in the
  // background rather than leave it running with nobody following it. Execution DELETEs
  // have a limit of their own, so the full limit that refused us does not block this.
  const cancelIfStarted = () => {
    if (mayHaveStarted) void deleteExecution(http, id, execId).catch(() => {});
  };

  // Phase 1: Start command via POST (idempotent via exec_id)
  while (!consumer.isDone) {
    try {
      const { stream } = await http.requestStream("POST", `/sandboxes/${id}/executions`, {
        data: {
          command: request.command,
          env: request.env,
          workdir: request.workdir,
          timeout_ms: request.timeoutMs,
          exec_id: execId,
        },
        signal,
      });
      mayHaveStarted = true;
      await consumer.consume(stream);
      if (consumer.isDone) break;
      // Stream ended without a terminal event (e.g. load-balancer timeout).
      // If we received events, switch to resume via GET; otherwise retry POST.
      if (consumer.lastSeq >= 0) break;
      if (++retries > MAX_RESUME_RETRIES) break;
      await delay(RESUME_DELAY_MS, signal);
    } catch (error) {
      // The client has already re-posted the same exec_id as its policy allows.
      if (isLimited(error) && !signal?.aborted) {
        cancelIfStarted();
        throw error;
      }
      await onError(error);
      mayHaveStarted = true;
      if (consumer.lastSeq >= 0) break; // Received events, switch to resume
    }
  }

  // Phase 2: Resume via GET (exec_id always known)
  while (!consumer.isDone) {
    try {
      const params: Record<string, string> = { follow: "true" };
      if (consumer.lastSeq >= 0) params.after = String(consumer.lastSeq);
      const { stream } = await http.requestStream("GET", `/sandboxes/${id}/executions/${execId}`, {
        params,
        signal,
      });
      await consumer.consume(stream);
      if (consumer.isDone) break;
      if (++retries > MAX_RESUME_RETRIES) break;
      await delay(RESUME_DELAY_MS, signal);
    } catch (error) {
      // The client has already retried this GET as its policy allows.
      if (isLimited(error) && !signal?.aborted) {
        cancelIfStarted();
        throw error;
      }
      await onError(error);
    }
  }

  void deleteExecution(http, id, execId).catch(() => {});
  return consumer.result();
}

export async function resumeExecution(
  http: HttpClient,
  sandboxId: string,
  execId: string,
  afterSeq?: number,
  options: RequestOptions = {},
): Promise<ExecResult> {
  const params: Record<string, string> = { follow: "true" };
  if (afterSeq !== undefined) {
    params.after = String(afterSeq);
  }

  const { stream } = await http.requestStream(
    "GET",
    `/sandboxes/${sandboxId}/executions/${execId}`,
    {
      params,
      signal: options.signal,
    },
  );

  const consumer = new ExecStreamConsumer();
  await consumer.consume(stream).catch((error: unknown) => {
    throw toAbortError(error, options.signal);
  });
  return consumer.result();
}

/** Returns the abort error when `signal` is aborted, else `error`. */
function toAbortError(error: unknown, signal: AbortSignal | undefined): unknown {
  if (signal?.aborted) {
    return new SandboxServiceError("Request aborted", 0);
  }
  return error;
}

export async function deleteExecution(
  http: HttpClient,
  sandboxId: string,
  execId: string,
  options: RequestOptions = {},
): Promise<void> {
  await http.requestVoid("DELETE", `/sandboxes/${sandboxId}/executions/${execId}`, {
    signal: options.signal,
  });
}

function isTransientError(error: unknown): boolean {
  if (error instanceof InvalidStreamEventError) {
    return true;
  }
  if (error instanceof SandboxServiceError) {
    return error.status === 0 || error.status === 503;
  }
  if (!(error instanceof Error)) return false;

  const code = (error as NodeJS.ErrnoException).code;
  if (code) {
    return TRANSIENT_ERROR_CODES.has(code);
  }

  return false;
}

function isLimited(error: unknown): error is SandboxServiceError {
  return error instanceof SandboxServiceError && error.status === 429;
}
