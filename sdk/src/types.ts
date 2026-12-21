/** Configuration for creating a SandboxClient instance. */
export interface SandboxClientOptions {
  /** API key for authenticating with the sandbox service. */
  apiKey?: string;
  /** Base URL of the sandbox service API. Required at runtime: the client throws if it is empty. */
  baseUrl?: string;
  /**
   * Retry policy for **transient** HTTP failures (see README).
   * Omit to use defaults; set `{ attempts: 0 }` to disable retries entirely.
   */
  retry?: RetryOptions;
  /**
   * Time limit in milliseconds for one attempt of a request, until its response is
   * complete. Defaults to 300000 (5 minutes); set to 0 for no limit. Must be an
   * integer, at most 2147483647.
   * Does not apply to `exec`, `resumeExecution`, `runCodeTask` and
   * `downloadCodeTaskOutput`, whose responses are streams, nor to `writeFiles` and the
   * upload of `publishSharedVolume`, whose upload time depends on its size.
   */
  requestTimeoutMs?: number;
}

/** Options that each SDK method that sends a request accepts. */
export interface RequestOptions {
  /** Aborts the request and its retries. */
  signal?: AbortSignal;
}

/**
 * Outbound network policy of a sandbox.
 * - `public`: the public internet; private and link-local ranges are blocked.
 * - `bifrost`: Docker only. No direct egress, with an inference relay at /run/bifrost.sock.
 * - `none`: no guest-initiated connection leaves the sandbox, DNS included.
 */
export type EgressMode = "public" | "none" | "bifrost";

/** A read-only volume to attach to a sandbox at creation, by name or by digest. */
export type SandboxVolumeRequest = (
  | { name: string; digest?: never }
  | { digest: string; name?: never }
) & {
  /** Absolute mount path below `/mnt/`. */
  mountPath: string;
  /** When true, a missing or failing volume is left out instead of failing the create. */
  optional?: boolean;
};

/** Options for creating a sandbox. */
export interface CreateSandboxOptions extends RequestOptions {
  /** UUID to create or reuse. The service generates one when omitted. */
  id?: string;
  /**
   * Delete the sandbox instead of stopping it when idle: it never reports
   * `stopped`, and requests past its idle window return 404. Defaults to false;
   * fixed at creation. Windows are documented under `POST /sandboxes` in API.md.
   */
  ephemeral?: boolean;
  /**
   * Outbound network policy, fixed at creation. Required so the choice is made
   * deliberately: code that runs untrusted input should ask for `none`.
   * Reconnecting to an existing `id` keeps the mode it was created with.
   */
  egress: EgressMode;
  /** Read-only volumes to attach at creation (at most 8). Fixed for the sandbox's lifetime. */
  volumes?: SandboxVolumeRequest[];
}

/** Retry policy for transient HTTP failures. */
export interface RetryOptions {
  /**
   * Number of retry attempts after the initial request.
   * Example: 3 means at most 4 total attempts. Defaults to 3; set to 0 to turn off retries.
   */
  attempts?: number;
  /** Initial backoff delay in milliseconds. Defaults to 200. */
  baseDelayMs?: number;
  /** Maximum backoff delay in milliseconds. Defaults to 10000. */
  maxDelayMs?: number;
  /**
   * HTTP statuses that should be retried. Defaults to [429, 503] (transient; see API.md).
   * Network/transport errors (status 0) are retried regardless of this list, within the
   * retry mode and `attempts`.
   */
  retryOnStatuses?: number[];
  /** Enable delay jitter (0.5x..1.5x). Defaults to true. */
  jitter?: boolean;
}

/** A volume attached to a sandbox at creation. */
export interface AttachedSandboxVolume {
  /** Volume name, omitted for an unnamed volume attached by digest. */
  name?: string;
  /** `sha256:` digest of the attached volume. */
  digest: string;
  /** Volume scope (for example `shared`). */
  scope: string;
  mountPath: string;
  optional: boolean;
  attached: true;
}

/** An optional volume requested at creation that was left out. */
export interface LeftOutSandboxVolume {
  name?: string;
  /** Omitted when requested by name and not found. */
  digest?: string;
  /** Omitted when the volume was not found. */
  scope?: string;
  mountPath: string;
  optional: true;
  attached: false;
  /** Why the volume was left out (for example `not_found`, `too_large`, `timeout`). */
  reason: string;
}

/** A volume requested for a sandbox at creation and whether it was attached. */
export type SandboxVolume = AttachedSandboxVolume | LeftOutSandboxVolume;

/** A tar of published content. */
export interface SharedVolume {
  /** `sha256:` digest of the tar as published. */
  digest: string;
  /** Omitted for a volume without a name. */
  name?: string;
  /** Size of the tar as published. */
  bytes: number;
  tar: {
    /** Entries of the tar, plus each parent directory it does not list. */
    entries: number;
    /** Total size of the regular files. */
    contentBytes: number;
    /** Length of the tar after decompression. */
    decompressedBytes: number;
  };
  /** The ext4 image a runner built of the tar. Omitted when the volume has none. */
  image?: { bytes: number; digest: string };
  /** Unix timestamp (seconds) when the volume became ready. */
  publishedAt: number;
}

/** Options for publishing a shared volume, from a file on disk or bytes in memory. */
export type PublishSharedVolumeOptions = (
  | {
      /** `sha256:` and the 64 lowercase hex digits of the SHA-256 of the file at `tarPath`. */
      digest: string;
      /** Path of the tar, plain or gzip-compressed, to publish. */
      tarPath: string;
      body?: never;
    }
  | {
      /** Tar or gzip-compressed tar bytes. The service hashes these bytes as sent. Do not mutate until the call settles. */
      body: Buffer | Uint8Array;
      /**
       * Expected `sha256:<64 lowercase hex>` digest of `body`. Computed from `body`
       * when omitted; verified against `body` when provided.
       */
      digest?: string;
      tarPath?: never;
    }
) & {
  /**
   * Name for the volume (1 to 128 chars of `a-z`, `0-9`, `.`, `_`, `-`, starting
   * and ending with a letter or digit). A name never moves to another digest.
   */
  name?: string;
} & RequestOptions;

export interface PublishedSharedVolume {
  /** False when the service already had the digest. */
  created: boolean;
  volume: SharedVolume;
}

/** Options for listing shared volumes. */
export interface ListSharedVolumesOptions extends RequestOptions {
  /** Return only the ready volume with this name (at most one), or `[]`. */
  name?: string;
}

/** Metadata for a sandbox instance. */
export interface SandboxRecord {
  id: string;
  /** `running` or `stopped` (idle-stopped; the next request wakes it). */
  status: string;
  /** Unix timestamp (seconds) when the sandbox was created. */
  createdAt: number;
  /** Unix timestamp (seconds) of last activity. */
  lastActiveAt: number;
  /** Whether the sandbox is deleted, rather than stopped, when it goes idle. */
  ephemeral: boolean;
  /** Outbound network policy the sandbox was created with. */
  egress: EgressMode;
  /**
   * Owning tenant id, or `__admin__` for a sandbox created with an admin key.
   * A tenant key only ever sees its own id. Undefined against services that
   * predate the field.
   */
  tenantId?: string;
  /** Volumes requested at creation, in request order. Omitted for sandboxes without any. */
  volumes?: SandboxVolume[];
}

/** Directory entry returned by the file listing API. */
export interface FileEntry {
  name: string;
  size: number;
  isDir: boolean;
  type: "file" | "directory";
  /** ISO 8601 last-modified timestamp. */
  modTime: string;
}

/** File or directory metadata returned by the stat API. */
export interface FileStat {
  name: string;
  path: string;
  type: "file" | "directory";
  size: number;
  /** ISO 8601 creation timestamp. */
  createdAt: string;
  /** ISO 8601 last-modified timestamp. */
  modifiedAt: string;
}

/** Request payload for executing a command in a sandbox. */
export interface ExecRequest extends RequestOptions {
  /** Aborts the request and its retries. Aborting also cancels the running command. */
  signal?: AbortSignal;
  /** Shell command to execute (run via `/bin/sh -c`). */
  command: string;
  /** Environment variables to set for the command. */
  env?: Record<string, string | undefined>;
  /** Working directory for the command. */
  workdir?: string;
  /** Maximum execution time in milliseconds. Defaults to 5 minutes. */
  timeoutMs?: number;
  /** Called with each chunk of stdout data as it arrives. */
  onStdout?: (data: string) => void;
  /** Called with each chunk of stderr data as it arrives. */
  onStderr?: (data: string) => void;
}

/** Aggregated result of a completed command execution. */
export interface ExecResult {
  exitCode: number;
  stdout: string;
  stderr: string;
  /** Wall-clock execution time in milliseconds. */
  executionTimeMs: number;
  /** Whether the command was killed due to timeout. */
  timedOut: boolean;
  /** Whether the command was terminated by a signal. */
  killed: boolean;
  /** True when exitCode is 0. */
  success: boolean;
}

/** Accepted content types for file write operations. */
export type FileContent = string | Buffer | Uint8Array;

/** Options for listing files in a sandbox directory. */
export interface ListFilesOptions extends RequestOptions {
  /** Directory path to list. Defaults to root. */
  path?: string;
  /** List files recursively. */
  recursive?: boolean;
  /** Filter by file extension (e.g. `.ts`). */
  extension?: string;
}

/** Request payload for copying a file or directory. */
export interface CopyFileRequest {
  src: string;
  dest: string;
  recursive?: boolean;
  overwrite?: boolean;
}

/** Request payload for moving or renaming a file or directory. */
export interface MoveFileRequest {
  src: string;
  dest: string;
  overwrite?: boolean;
}

/** Options for deleting a file or directory. */
export interface DeleteFileOptions extends RequestOptions {
  /** Remove non-empty directories. */
  recursive?: boolean;
  /** Ignore "not found" errors. */
  force?: boolean;
}

// Wire-format types (snake_case from the API)

export type SandboxVolumeWire = {
  name?: string;
  digest?: string;
  scope?: string;
  mount_path: string;
  optional: boolean;
  attached: boolean;
  reason?: string;
};

export type SandboxWireResponse = {
  id: string;
  status: string;
  created_at: number;
  last_active_at: number;
  /** Absent from services that predate the ephemeral flag; mapped to `false`. */
  ephemeral?: boolean;
  /** Absent from services that predate egress modes; mapped to `public`, the only policy they had. */
  egress?: EgressMode;
  /** Absent from services that predate sandbox ownership in responses. */
  tenant_id?: string;
  /** Absent when the sandbox has no volumes or the service predates them. */
  volumes?: SandboxVolumeWire[];
};

export type SharedVolumeWireResponse = {
  digest: string;
  name?: string;
  bytes: number;
  tar: { entries: number; content_bytes: number; decompressed_bytes: number };
  image?: { bytes: number; digest: string };
  published_at: number;
};

export type FileEntryWireResponse = {
  name: string;
  size: number;
  is_dir: boolean;
  type: "file" | "directory";
  mod_time: string;
};

export type FileStatWireResponse = {
  name: string;
  path: string;
  type: "file" | "directory";
  size: number;
  created_at: string;
  modified_at: string;
};

/** Initial event emitted at the start of every exec stream. */
export type ExecStartedEvent = { type: "started"; seq: number; exec_id: string };
/** Streamed stdout chunk from exec. */
export type ExecStdoutEvent = { type: "stdout"; data: string; seq: number };
/** Streamed stderr chunk from exec. */
export type ExecStderrEvent = { type: "stderr"; data: string; seq: number };
/** Final exit event from exec with process metadata. */
export type ExecExitEvent = {
  type: "exit";
  exit_code: number;
  success: boolean;
  execution_time_ms: number;
  timed_out: boolean;
  killed: boolean;
  seq: number;
};
/** Error event — may originate from the server (with seq) or from client-side parsing (without). */
export type ExecErrorEvent = { type: "error"; error: string; seq?: number };
/** Discriminated union of all NDJSON exec stream events. */
export type ExecEvent =
  | ExecStartedEvent
  | ExecStdoutEvent
  | ExecStderrEvent
  | ExecExitEvent
  | ExecErrorEvent;
