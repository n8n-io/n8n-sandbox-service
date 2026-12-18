import { Readable } from "node:stream";
import { InvalidStreamEventError, SandboxServiceError } from "../errors";
import type { HttpClient } from "../http";
import { readNdjsonLines } from "../ndjson";
import type { RequestOptions } from "../types";
import { destroyStreams, multipartBody, type MultipartPart } from "./multipart";
import type {
  CodeSandbox,
  CodeTaskEvent,
  CodeTaskEventType,
  CreateCodeSandboxOptions,
  DeleteCodeSandboxOptions,
  RunCodeTaskOptions,
} from "./types";

/** The input path of RunCodeTaskOptions.taskInput. */
const TASK_INPUT_PATH = "task.json";

const EVENT_TYPES: ReadonlySet<CodeTaskEventType> = new Set<CodeTaskEventType>([
  "accepted",
  "heartbeat",
  "done",
  "error",
]);

/** Returns the current code sandbox of `options.name`, or creates one. */
export async function createCodeSandbox(
  http: HttpClient,
  options: CreateCodeSandboxOptions,
): Promise<CodeSandbox> {
  const { signal, ...settings } = options;
  return http.requestJson<CodeSandbox>("POST", "/code/sandboxes", {
    data: settings,
    signal,
    // Idempotent on the name: a repeated create returns the same sandbox.
    retry: "always",
    // Allow two minutes of activity lag plus the deletion buffer, but bound bad headers.
    maxRetryAfterMs: 180_000,
  });
}

/**
 * Deletes a code sandbox and stops all its tasks, at once or after a grace
 * period. Treats 404 as success so retries after a dropped answer stay
 * idempotent.
 */
export async function deleteCodeSandbox(
  http: HttpClient,
  id: string,
  options: DeleteCodeSandboxOptions = {},
): Promise<void> {
  await deleteIgnoringNotFound(
    http,
    codeSandboxPath(id),
    options.signal,
    gracePeriodParams(options.gracePeriodSeconds),
  );
}

/**
 * Deletes all code sandboxes of `name`, draining ones too, and stops all their
 * tasks. With a grace period above 0, makes the sandbox that holds the name
 * draining. Treats 404 as success so retries after a dropped answer stay
 * idempotent.
 */
export async function deleteCodeSandboxByName(
  http: HttpClient,
  name: string,
  options: DeleteCodeSandboxOptions = {},
): Promise<void> {
  await deleteIgnoringNotFound(
    http,
    `/code/sandboxes/names/${encodeURIComponent(name)}`,
    options.signal,
    gracePeriodParams(options.gracePeriodSeconds),
  );
}

async function deleteIgnoringNotFound(
  http: HttpClient,
  path: string,
  signal: AbortSignal | undefined,
  params: Record<string, string> = {},
): Promise<void> {
  try {
    await http.requestVoid("DELETE", path, { params, signal });
  } catch (err) {
    if (err instanceof SandboxServiceError && err.status === 404) return;
    throw err;
  }
}

/**
 * Deletes all code sandboxes of `group`. Resolves when the service deleted them
 * or, with a grace period above 0, when it accepted the delete.
 */
export async function deleteCodeSandboxGroup(
  http: HttpClient,
  group: string,
  options: DeleteCodeSandboxOptions = {},
): Promise<void> {
  await http.requestVoid("DELETE", `/code/sandbox-groups/${encodeURIComponent(group)}`, {
    params: gracePeriodParams(options.gracePeriodSeconds),
    signal: options.signal,
  });
}

/** Returns the query parameters of a delete. No grace period gives no parameter. */
function gracePeriodParams(gracePeriodSeconds: number | undefined): Record<string, string> {
  return gracePeriodSeconds === undefined ? {} : { gracePeriodSeconds: String(gracePeriodSeconds) };
}

/**
 * Runs a task in code sandbox `sandboxId`. Resolves when the response starts,
 * with the task events as they arrive. Ending the iteration early closes the
 * stream.
 */
export async function runCodeTask(
  http: HttpClient,
  sandboxId: string,
  options: RunCodeTaskOptions,
): Promise<AsyncGenerator<CodeTaskEvent, void, undefined>> {
  const inputs = options.inputs ?? [];
  let spec: string;
  let tasksPath: string;
  try {
    tasksPath = `${codeSandboxPath(sandboxId)}/tasks`;
    if (inputs.some((input) => input.path === TASK_INPUT_PATH)) {
      throw new Error(`Pass the ${TASK_INPUT_PATH} content as taskInput, not in inputs`);
    }
    spec = JSON.stringify(options.spec);
  } catch (error) {
    destroyStreams([options.taskInput, ...inputs.map((input) => input.content)]);
    throw error;
  }
  const parts: MultipartPart[] = [
    { name: "spec", contentType: "application/json", content: spec },
    {
      name: "input",
      filename: TASK_INPUT_PATH,
      contentType: "application/json",
      content: options.taskInput,
    },
    ...inputs.map((input) => ({
      name: "input",
      filename: input.path,
      contentType: input.contentType ?? "application/octet-stream",
      content: input.content,
    })),
  ];
  const { contentType, body, destroy: destroyUpload } = multipartBody(parts);

  let stream: Readable;
  try {
    ({ stream } = await http.requestStream("POST", tasksPath, {
      data: body,
      headers: { "Content-Type": contentType },
      signal: options.signal,
      // The inputs can be streams, which cannot be sent twice. A task can also
      // have run when the outcome is unknown, so the caller decides on a retry.
      retry: "never",
    }));
  } catch (error) {
    destroyUpload();
    throw error;
  }
  const { signal } = options;
  const closed = { value: false };
  const release = () => {
    closed.value = true;
    signal?.removeEventListener("abort", release);
    stream.destroy();
    destroyUpload();
  };
  // The response stream outlives the request, so an abort closes it here.
  if (signal?.aborted) release();
  else signal?.addEventListener("abort", release, { once: true });
  return releasingOnClose(readTaskEvents(stream, release, closed, signal), release);
}

/**
 * Cancels task `taskId` in code sandbox `sandboxId`. Resolves when the cancel
 * is requested. The task stream then ends with an `error` event with code
 * `cancelled`. For a finished task, it removes the task's kept output files.
 * Fails with status 404 when the sandbox has no task with this ID.
 */
export async function cancelCodeTask(
  http: HttpClient,
  sandboxId: string,
  taskId: string,
  options: RequestOptions = {},
): Promise<void> {
  await http.requestVoid("DELETE", taskPath(sandboxId, taskId), { signal: options.signal });
}

/**
 * Downloads output file `path` of task `taskId` in code sandbox `sandboxId`.
 * Resolves when the response starts. Fails with status 404 when the task has
 * no such output file. Aborting `signal` destroys the stream. Retries stop
 * when the response starts. A connection that fails later fails the stream
 * with a Node.js error.
 */
export async function downloadCodeTaskOutput(
  http: HttpClient,
  sandboxId: string,
  taskId: string,
  path: string,
  options: RequestOptions = {},
): Promise<Readable> {
  const requestPath = outputFilePath(sandboxId, taskId, path);
  const { stream } = await withSignalUntilSettled(options.signal, (signal) =>
    http.requestStream("GET", requestPath, { signal }),
  );
  destroyOnAbort(stream, options.signal);
  return stream;
}

/**
 * Runs `request` with a signal that follows `signal` until `request` settles.
 * Axios ends a response stream without an error when its own signal aborts.
 */
async function withSignalUntilSettled<T>(
  signal: AbortSignal | undefined,
  request: (signal: AbortSignal) => Promise<T>,
): Promise<T> {
  const controller = new AbortController();
  const abort = () => controller.abort();
  signal?.addEventListener("abort", abort, { once: true });
  if (signal?.aborted) {
    abort();
  }
  try {
    return await request(controller.signal);
  } finally {
    signal?.removeEventListener("abort", abort);
  }
}

/** Destroys `stream` with a status 0 error when `signal` aborts or has aborted. */
function destroyOnAbort(stream: Readable, signal: AbortSignal | undefined): void {
  const destroy = () => stream.destroy(new SandboxServiceError("Request aborted", 0));
  if (signal?.aborted) {
    destroy();
  } else if (signal && !stream.destroyed) {
    signal.addEventListener("abort", destroy, { once: true });
    stream.once("close", () => signal.removeEventListener("abort", destroy));
  }
}

/**
 * Deletes the output files of task `taskId` in code sandbox `sandboxId`.
 * Cancels the task if it still runs. Treats 404 as success.
 */
export async function deleteCodeTaskOutputs(
  http: HttpClient,
  sandboxId: string,
  taskId: string,
  options: RequestOptions = {},
): Promise<void> {
  await deleteIgnoringNotFound(http, taskPath(sandboxId, taskId), options.signal);
}

/**
 * Returns the request path of a code sandbox. Throws when `sandboxId` is not a
 * UUID. An ID such as ".." would change the request path.
 */
function codeSandboxPath(sandboxId: string): string {
  if (!SANDBOX_ID_PATTERN.test(sandboxId)) {
    throw new Error("Invalid sandbox ID");
  }
  // The service accepts lowercase UUIDs only.
  return `/code/sandboxes/${sandboxId.toLowerCase()}`;
}

/** Returns the request path of a task. Throws when an ID is not valid. */
function taskPath(sandboxId: string, taskId: string): string {
  const sandboxPath = codeSandboxPath(sandboxId);
  if (!TASK_ID_PATTERN.test(taskId)) {
    throw new Error(`Invalid task ID: ${JSON.stringify(taskId)}`);
  }
  return `${sandboxPath}/tasks/${taskId}`;
}

/** Returns the request path of a task output file. Throws when an ID or `path` is not valid. */
function outputFilePath(sandboxId: string, taskId: string, path: string): string {
  if (!isValidOutputPath(path)) {
    throw new Error("Invalid output path");
  }
  return `${taskPath(sandboxId, taskId)}/outputs/${path.split("/").map(encodeURIComponent).join("/")}`;
}

const TASK_ID_PATTERN = /^[a-zA-Z0-9_-]{1,128}$/;

const SANDBOX_ID_PATTERN =
  /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

const MAX_OUTPUT_PATH_BYTES = 1024;

/**
 * Reports whether the service accepts `path` as an output path: at most 1024
 * bytes, with no empty, `.` or `..` element, and no `\` or NUL.
 */
function isValidOutputPath(path: string): boolean {
  return (
    Buffer.byteLength(path) <= MAX_OUTPUT_PATH_BYTES &&
    !path.includes("\\") &&
    !path.includes("\u0000") &&
    path.split("/").every((element) => element !== "" && element !== "." && element !== "..")
  );
}

/**
 * Wraps events so that return() and throw() call release, also before the
 * first next(): a generator that has not started skips its finally block.
 * release comes first, because the generator queues return() and throw()
 * behind a next() that waits for an event.
 */
function releasingOnClose(
  events: AsyncGenerator<CodeTaskEvent, void, undefined>,
  release: () => void,
): AsyncGenerator<CodeTaskEvent, void, undefined> {
  const wrapper: AsyncGenerator<CodeTaskEvent, void, undefined> = {
    next: () => events.next(),
    return: (value) => {
      release();
      return events.return(value);
    },
    throw: (error) => {
      release();
      return events.throw(error);
    },
    [Symbol.asyncIterator]: () => wrapper,
  };
  return wrapper;
}

async function* readTaskEvents(
  stream: Readable,
  release: () => void,
  closed: { value: boolean },
  signal?: AbortSignal,
): AsyncGenerator<CodeTaskEvent, void, undefined> {
  try {
    for await (const line of readNdjsonLines(stream)) {
      // One chunk can hold many lines, which are yielded after an abort too.
      if (signal?.aborted) throw new SandboxServiceError("Request aborted", 0);
      yield parseTaskEvent(line);
    }
  } catch (error) {
    if (error instanceof InvalidStreamEventError) throw error;
    // An abort destroys the stream, which fails the read with an error of its own.
    if (signal?.aborted) throw new SandboxServiceError("Request aborted", 0);
    // The caller closed the events while a read was pending.
    if (closed.value) return;
    throw error;
  } finally {
    release();
  }
}

function parseTaskEvent(line: string): CodeTaskEvent {
  let json: unknown;
  try {
    json = JSON.parse(line);
  } catch (error) {
    throw new InvalidStreamEventError(line, error);
  }
  if (
    typeof json !== "object" ||
    json === null ||
    !EVENT_TYPES.has((json as { type?: unknown }).type as CodeTaskEventType)
  ) {
    throw new InvalidStreamEventError(line);
  }
  return json as CodeTaskEvent;
}
