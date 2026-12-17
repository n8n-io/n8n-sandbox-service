import type { Readable } from "node:stream";
import type { FileContent, RequestOptions } from "../types";

/** Runtime of a code sandbox. */
export type CodeRuntime = "n8n-js" | "n8n-python";

/** Options for creating a code sandbox. */
export interface CreateCodeSandboxOptions extends RequestOptions {
  /**
   * Chosen by the caller: 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `.`,
   * `_`, `:` and `-`. Creates of one name return the same sandbox while its
   * settings are equal; other settings fail with `409`.
   */
  name: string;
  /**
   * Group of the sandbox for `deleteCodeSandboxGroup`, under the same rule as
   * `name`. It is not a setting, so the current sandbox of a name keeps the
   * group that it has.
   */
  group?: string;
  runtime: CodeRuntime;
  /**
   * Version of the runtime. Should match the n8n version. 1 to 64 characters
   * from `A-Z`, `a-z`, `0-9`, `.`, `+` and `-`, ending with a letter or a
   * digit. The create of a new sandbox fails with `422` and reason
   * `runtime_volume_not_found` if the runtime volume of `runtime` and this
   * version is not published.
   */
  runtimeVersion: string;
  /**
   * Number of lanes: each lane runs one task at a time. Not applied yet: the
   * sandbox runs one lane. More than the service maximum fails with `400`.
   */
  maxConcurrency: number;
  /** Total sandbox memory in MB. At least 64. More than the service maximum fails with `400`. */
  memoryMb: number;
  /** Not applied yet. More than the service maximum fails with `400`. */
  idleTimeoutMs?: number;
  maxAgeMs?: number;
}

/** Options for a delete of code sandboxes. */
export interface DeleteCodeSandboxOptions extends RequestOptions {
  /**
   * Time in seconds that the running tasks get to finish before the service
   * deletes their sandbox. A whole number from 0 to 1800. Default 0, which
   * deletes at once. Another value fails with `400`.
   */
  gracePeriodSeconds?: number;
}

/**
 * Limits a code sandbox runs with. Only `memoryMb` is the value of the create.
 * The service sets the other two: it does not apply their create values yet.
 */
export interface CodeSandboxLimits {
  maxConcurrency: number;
  memoryMb: number;
  /** `0` when the sandbox has no idle timeout. */
  idleTimeoutMs: number;
}

/** A code sandbox, as returned by `createCodeSandbox`. */
export interface CodeSandbox {
  id: string;
  name: string;
  /** True only for the create that made the sandbox. */
  created: boolean;
  state: "ready";
  limits: CodeSandboxLimits;
}

/**
 * Settings of one task run, sent as the first part of the request. The daemon
 * reads them before the inputs, and refuses the task if they are not valid.
 * Encoded as JSON, at most 1 KiB.
 */
export interface CodeTaskSpec {
  /**
   * Identifies the task in its events. 1 to 128 characters from `A-Z`, `a-z`,
   * `0-9`, `_` and `-`. Use a new ID for each task: the sandbox refuses an ID
   * it already started with `409`.
   */
  taskId: string;
  /**
   * Execution timeout of the task in milliseconds. Must be positive. The
   * sandbox lowers a larger value to its own maximum (default 1 minute). Upload
   * and runtime startup do not count toward it.
   */
  timeoutMs: number;
  /**
   * Maximum size in bytes of the `result.json` that the events include as
   * `result`. Default and maximum 1 MiB.
   */
  inlineResultMaxBytes?: number;
}

/** A binary input file of a code task. */
export interface CodeTaskBinaryInput {
  /** Relative path of the file in the task, such as `bin/0`. Must not be `task.json`. */
  path: string;
  /** File content. A stream is sent as it is read, without buffering. */
  content: FileContent | Readable;
  /** MIME type of the content, such as `image/png`. Default `application/octet-stream`. */
  contentType?: string;
}

/** Options for running a code task. */
export interface RunCodeTaskOptions extends RequestOptions {
  spec: CodeTaskSpec;
  /**
   * JSON content of the task, sent as the `task.json` input. A stream is sent
   * as it is read, without buffering.
   */
  taskInput: FileContent | Readable;
  /** Binary input files of the task. */
  inputs?: CodeTaskBinaryInput[];
  /** Aborts the upload and closes the event stream. */
  signal?: AbortSignal;
}

/** The runtime received the task. */
export interface CodeTaskAcceptedEvent {
  type: "accepted";
  taskId: string;
}

/** The task still runs. Sent every 5 seconds. */
export interface CodeTaskHeartbeatEvent {
  type: "heartbeat";
  taskId: string;
}

/** An output file of a task that completed. */
export interface CodeTaskOutput {
  /** Path relative to the task's output directory. */
  path: string;
  /** Size in bytes. */
  size: number;
}

/** Terminal event of a task that completed. */
export interface CodeTaskDoneEvent {
  type: "done";
  taskId: string;
  /** Content of `result.json`, or null when the file is missing or larger than `inlineResultMaxBytes`. */
  result: unknown;
  /** Output files of the task. Empty when there are none. */
  outputs: CodeTaskOutput[];
  /**
   * ISO 8601 time until which the output files can be downloaded. Only when
   * `outputs` is not empty. `cancelCodeTask` or a daemon shutdown removes
   * them earlier.
   */
  outputExpiresAt?: string;
}

/**
 * Why a task failed:
 * - `user_error`: the task code failed.
 * - `invalid`: the outputs or `result.json` are not valid, or are too large.
 * - `output_limit`: the task completed, but the daemon has no room to keep
 *   its output files.
 * - `crashed`: the runtime is not available or stopped, or the task completed
 *   but the daemon shut down before it could keep the output files.
 * - `timeout`: the task ran longer than its timeout.
 * - `cancelled`: the task was cancelled, for example because its stream
 *   closed.
 *
 * If the runtime does not stop a timed-out or cancelled task within 5 seconds,
 * the daemon stops the runtime. Its other tasks then end with `crashed`, and
 * later tasks in the sandbox fail.
 */
export type CodeTaskErrorCode =
  | "user_error"
  | "invalid"
  | "output_limit"
  | "crashed"
  | "timeout"
  | "cancelled";

/** Terminal event of a task that failed. */
export interface CodeTaskErrorEvent {
  type: "error";
  taskId: string;
  code: CodeTaskErrorCode;
  message: string;
  /** The error from the runtime. Only for `user_error`. */
  userError?: unknown;
  /**
   * Content of `result.json`, when it is valid and small enough. Only for
   * `user_error`, and for a completed task whose output files the daemon could
   * not keep (`output_limit` or `crashed`).
   */
  result?: unknown;
}

/** An event of a code task. The last event is `done` or `error`. */
export type CodeTaskEvent =
  | CodeTaskAcceptedEvent
  | CodeTaskHeartbeatEvent
  | CodeTaskDoneEvent
  | CodeTaskErrorEvent;

/** The type of each code task event. */
export type CodeTaskEventType = CodeTaskEvent["type"];
