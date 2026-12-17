import type { Readable } from "node:stream";
import { exec, resumeExecution, deleteExecution } from "./exec";
import {
  readFile,
  writeFile,
  writeFiles,
  appendFile,
  deleteFile,
  copyFile,
  moveFile,
  mkdir,
  listFiles,
  stat,
} from "./files";
import {
  cancelCodeTask,
  createCodeSandbox,
  deleteCodeSandbox,
  deleteCodeSandboxByName,
  deleteCodeSandboxGroup,
  deleteCodeTaskOutputs,
  downloadCodeTaskOutput,
  runCodeTask,
} from "./code-tasks/code-sandboxes";
import type {
  CodeSandbox,
  CodeTaskEvent,
  CreateCodeSandboxOptions,
  DeleteCodeSandboxOptions,
  RunCodeTaskOptions,
} from "./code-tasks/types";
import { HttpClient } from "./http";
import { createSandbox, getSandbox, deleteSandbox } from "./sandboxes";
import {
  publishSharedVolume,
  getSharedVolume,
  listSharedVolumes,
  deleteSharedVolume,
} from "./shared-volumes";
import type {
  CopyFileRequest,
  CreateSandboxOptions,
  DeleteFileOptions,
  ExecRequest,
  ExecResult,
  FileContent,
  FileEntry,
  FileStat,
  ListFilesOptions,
  ListSharedVolumesOptions,
  MoveFileRequest,
  PublishSharedVolumeOptions,
  PublishedSharedVolume,
  SandboxClientOptions,
  SandboxRecord,
  SharedVolume,
  RequestOptions,
} from "./types";

/**
 * High-level client for interacting with the sandbox service HTTP API.
 */
export class SandboxClient {
  private readonly http: HttpClient;

  /**
   * Creates a sandbox service client.
   */
  constructor(options: SandboxClientOptions) {
    this.http = new HttpClient(
      options.baseUrl ?? "",
      options.apiKey,
      options.retry,
      options.requestTimeoutMs,
    );
  }

  // #region Sandbox lifecycle

  /**
   * Creates a new sandbox. `options.egress` is required.
   */
  async createSandbox(options: CreateSandboxOptions): Promise<SandboxRecord> {
    return createSandbox(this.http, options);
  }

  /**
   * Fetches a sandbox by ID.
   */
  async getSandbox(id: string, options?: RequestOptions): Promise<SandboxRecord> {
    return getSandbox(this.http, id, options);
  }

  /**
   * Deletes a sandbox by ID. A 404 (already gone) is treated as success.
   */
  async deleteSandbox(id: string, options?: RequestOptions): Promise<void> {
    return deleteSandbox(this.http, id, options);
  }

  // #endregion
  // #region Code sandboxes

  /**
   * Returns the current code sandbox of `options.name`, or creates one.
   */
  async createCodeSandbox(options: CreateCodeSandboxOptions): Promise<CodeSandbox> {
    return createCodeSandbox(this.http, options);
  }

  /**
   * Runs a task in a code sandbox. Resolves when the response starts, with the
   * task events as they arrive. Never retried: see README "Code sandboxes".
   */
  async runCodeTask(
    sandboxId: string,
    options: RunCodeTaskOptions,
  ): Promise<AsyncGenerator<CodeTaskEvent, void, undefined>> {
    return runCodeTask(this.http, sandboxId, options);
  }

  /**
   * Deletes a code sandbox by ID and stops all its tasks. With
   * `options.gracePeriodSeconds` above 0, the sandbox frees its name at once
   * and its running tasks get that time to finish before the service deletes
   * it. A service that does not know this option deletes at once. A 404
   * (already gone) is treated as success.
   */
  async deleteCodeSandbox(id: string, options?: DeleteCodeSandboxOptions): Promise<void> {
    return deleteCodeSandbox(this.http, id, options);
  }

  /**
   * Deletes all code sandboxes of a name, draining ones too, and stops all their
   * tasks. With `options.gracePeriodSeconds` above 0, the sandbox that holds
   * the name frees it at once and its running tasks get that time to finish
   * before the service deletes it. A service that does not know this option
   * deletes at once. A 404 (none left) is treated as success.
   */
  async deleteCodeSandboxByName(name: string, options?: DeleteCodeSandboxOptions): Promise<void> {
    return deleteCodeSandboxByName(this.http, name, options);
  }

  /**
   * Deletes all code sandboxes of the caller's tenant that have `group`, and
   * stops all their tasks. With `options.gracePeriodSeconds` above 0, each
   * sandbox frees its name at once and its running tasks get that time to
   * finish before the service deletes it. A group with no sandbox is not an
   * error.
   */
  async deleteCodeSandboxGroup(group: string, options?: DeleteCodeSandboxOptions): Promise<void> {
    return deleteCodeSandboxGroup(this.http, group, options);
  }

  /**
   * Cancels a running task in a code sandbox. Its stream then ends with an
   * `error` event with code `cancelled`. For a finished task, it removes the
   * task's output files. Fails with status 404 when the sandbox has no task
   * with this ID.
   */
  async cancelCodeTask(sandboxId: string, taskId: string, options?: RequestOptions): Promise<void> {
    return cancelCodeTask(this.http, sandboxId, taskId, options);
  }

  /**
   * Downloads an output file of a finished task in a code sandbox. Resolves
   * when the response starts, with the file content as it arrives. Fails with
   * status 404 when the task has no such output file.
   */
  async downloadCodeTaskOutput(
    sandboxId: string,
    taskId: string,
    path: string,
    options?: RequestOptions,
  ): Promise<Readable> {
    return downloadCodeTaskOutput(this.http, sandboxId, taskId, path, options);
  }

  /**
   * Deletes the output files of a task in a code sandbox, and cancels the task
   * if it still runs. A 404 (no such task) is treated as success.
   */
  async deleteCodeTaskOutputs(
    sandboxId: string,
    taskId: string,
    options?: RequestOptions,
  ): Promise<void> {
    return deleteCodeTaskOutputs(this.http, sandboxId, taskId, options);
  }

  // #endregion
  // #region Shared volumes

  /**
   * Publishes a tar file or in-memory bytes as a shared volume. Requires an
   * admin or volume publisher key.
   */
  async publishSharedVolume(options: PublishSharedVolumeOptions): Promise<PublishedSharedVolume> {
    return publishSharedVolume(this.http, options);
  }

  /**
   * Fetches a ready shared volume by its `sha256:` digest. Requires an admin
   * or volume publisher key.
   */
  async getSharedVolume(digest: string, options?: RequestOptions): Promise<SharedVolume> {
    return getSharedVolume(this.http, digest, options);
  }

  /**
   * Lists ready shared volumes, newest first. Requires an admin or volume
   * publisher key. Pass `{ name }` to look up a volume by name (returns a
   * single-element array or `[]`), or filter the returned list by `volume.name`.
   */
  async listSharedVolumes(options?: ListSharedVolumesOptions): Promise<SharedVolume[]> {
    return listSharedVolumes(this.http, options);
  }

  /**
   * Deletes a shared volume by its `sha256:` digest. Requires an admin or
   * volume publisher key. A 404 (already gone) is treated as success.
   */
  async deleteSharedVolume(digest: string, options?: RequestOptions): Promise<void> {
    return deleteSharedVolume(this.http, digest, options);
  }

  // #endregion
  // #region Command execution

  /**
   * Executes a command inside a sandbox.
   */
  async exec(id: string, request: ExecRequest): Promise<ExecResult> {
    return exec(this.http, id, request);
  }

  /**
   * Resumes or replays an execution, returning the aggregated result.
   */
  async resumeExecution(
    sandboxId: string,
    execId: string,
    afterSeq?: number,
    options?: RequestOptions,
  ): Promise<ExecResult> {
    return resumeExecution(this.http, sandboxId, execId, afterSeq, options);
  }

  /**
   * Cancels and deletes an execution.
   */
  async deleteExecution(
    sandboxId: string,
    execId: string,
    options?: RequestOptions,
  ): Promise<void> {
    return deleteExecution(this.http, sandboxId, execId, options);
  }

  // #endregion
  // #region File operations

  /**
   * Reads a file from a sandbox.
   */
  async readFile(id: string, path: string, options?: RequestOptions): Promise<Buffer> {
    return readFile(this.http, id, path, options);
  }

  /**
   * Writes a file into a sandbox.
   */
  async writeFile(
    id: string,
    path: string,
    content: FileContent,
    overwrite?: boolean,
    options?: RequestOptions,
  ): Promise<void> {
    return writeFile(this.http, id, path, content, overwrite, options);
  }

  /**
   * Writes many files into a sandbox in one request, creating parent directories
   * and overwriting existing files. Files are written in order; if one fails, the
   * ones before it stay written.
   */
  async writeFiles(
    id: string,
    files: Array<{ path: string; content: FileContent }>,
    options?: RequestOptions,
  ): Promise<void> {
    return writeFiles(this.http, id, files, options);
  }

  /**
   * Appends content to a file in a sandbox.
   */
  async appendFile(
    id: string,
    path: string,
    content: FileContent,
    options?: RequestOptions,
  ): Promise<void> {
    return appendFile(this.http, id, path, content, options);
  }

  /**
   * Deletes a file or directory from a sandbox.
   */
  async deleteFile(id: string, path: string, options?: DeleteFileOptions): Promise<void> {
    return deleteFile(this.http, id, path, options);
  }

  /**
   * Copies a file or directory inside a sandbox.
   */
  async copyFile(id: string, request: CopyFileRequest, options?: RequestOptions): Promise<void> {
    return copyFile(this.http, id, request, options);
  }

  /**
   * Moves or renames a file or directory inside a sandbox.
   */
  async moveFile(id: string, request: MoveFileRequest, options?: RequestOptions): Promise<void> {
    return moveFile(this.http, id, request, options);
  }

  /**
   * Creates a directory inside a sandbox.
   */
  async mkdir(
    id: string,
    path: string,
    recursive?: boolean,
    options?: RequestOptions,
  ): Promise<void> {
    return mkdir(this.http, id, path, recursive, options);
  }

  /**
   * Lists files in a sandbox directory.
   */
  async listFiles(id: string, options?: ListFilesOptions): Promise<FileEntry[]> {
    return listFiles(this.http, id, options);
  }

  /**
   * Returns metadata for a sandbox file or directory.
   */
  async stat(id: string, path: string, options?: RequestOptions): Promise<FileStat> {
    return stat(this.http, id, path, options);
  }

  // #endregion
}
