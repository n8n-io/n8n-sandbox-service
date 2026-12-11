import { createHash } from "node:crypto";
import { constants, createReadStream } from "node:fs";
import { access, stat } from "node:fs/promises";
import { delay } from "./delay";
import { SandboxServiceError } from "./errors";
import type { HttpClient } from "./http";
import type {
  ListSharedVolumesOptions,
  PublishSharedVolumeOptions,
  PublishedSharedVolume,
  SharedVolume,
  SharedVolumeWireResponse,
  RequestOptions,
} from "./types";

const DIGEST_PATTERN = /^sha256:[0-9a-f]{64}$/;
const PUBLISH_IN_PROGRESS_REASON = "publish_in_progress";
const NO_CAPACITY_REASON = "no_capacity";
const PUBLISH_INTERRUPTED_REASON = "publish_interrupted";
// The service sends Retry-After: 30; cap at 60 s so a bad header cannot stall indefinitely.
const MAX_RETRY_AFTER_MS = 60_000;

/** The message of the service for the reason `name_mismatch`. */
const NAME_MISMATCH_MESSAGE =
  "this shared volume has another name; delete it to publish it under a new one";

/**
 * Publishes a tar from `options.tarPath` or `options.body` as a shared volume,
 * unless the service already has the digest under `options.name`.
 * @throws {Error} when the digest is invalid or does not match `options.body`
 * @throws {SandboxServiceError} with reason `name_mismatch` when the service has the digest under another name
 */
export async function publishSharedVolume(
  http: HttpClient,
  options: PublishSharedVolumeOptions,
): Promise<PublishedSharedVolume> {
  const { name, signal } = options;
  const payload = options.body !== undefined ? toBuffer(options.body) : undefined;
  const digest = resolveDigest(options, payload);

  // The service answers a publish of a known digest without reading the body.
  // So ask first, and do not start an upload that it would drop.
  const published = await findSharedVolume(http, digest, signal);
  if (published && hasOtherName(published, name)) {
    throw new SandboxServiceError(NAME_MISMATCH_MESSAGE, 409, 409, "name_mismatch");
  }
  if (published && hasRequestedName(published, name)) {
    return { created: false, volume: published };
  }

  return uploadSharedVolume(http, digest, name, signal, payload, options.tarPath);
}

export async function getSharedVolume(
  http: HttpClient,
  digest: string,
  options: RequestOptions = {},
): Promise<SharedVolume> {
  checkDigest(digest);
  const wire = await http.requestJson<SharedVolumeWireResponse>(
    "GET",
    `/shared-volumes/${digest}`,
    { signal: options.signal },
  );
  return mapSharedVolume(wire);
}

export async function listSharedVolumes(
  http: HttpClient,
  options?: ListSharedVolumesOptions,
): Promise<SharedVolume[]> {
  const params = options?.name !== undefined ? { name: options.name } : undefined;
  const wire = await http.requestJson<SharedVolumeWireResponse[]>("GET", "/shared-volumes", {
    params,
    signal: options?.signal,
  });
  return wire.map(mapSharedVolume);
}

/** Deletes a shared volume. Treats 404 as success so retries after a dropped 204 stay idempotent. */
export async function deleteSharedVolume(
  http: HttpClient,
  digest: string,
  options: RequestOptions = {},
): Promise<void> {
  checkDigest(digest);
  try {
    await http.requestVoid("DELETE", `/shared-volumes/${digest}`, { signal: options.signal });
  } catch (error) {
    if (error instanceof SandboxServiceError && error.status === 404) return;
    throw error;
  }
}

function resolveDigest(options: PublishSharedVolumeOptions, payload: Buffer | undefined): string {
  if (options.body !== undefined && payload !== undefined) {
    const computedDigest = `sha256:${createHash("sha256").update(payload).digest("hex")}`;
    if (options.digest !== undefined && options.digest !== computedDigest) {
      throw new Error(
        `Shared volume digest mismatch: expected ${options.digest}, computed ${computedDigest}`,
      );
    }
    return computedDigest;
  }
  const digest = options.digest ?? "";
  checkDigest(digest);
  return digest;
}

/**
 * Other characters, such as "..", would change the request path.
 * @throws {Error} when the digest is not `sha256:` and 64 lowercase hex digits
 */
function checkDigest(digest: string): void {
  if (!DIGEST_PATTERN.test(digest)) {
    throw new Error("Invalid digest: expected sha256:<64 lowercase hex digits>");
  }
}

/** Returns the ready shared volume of `digest`, or undefined when there is none. */
async function findSharedVolume(
  http: HttpClient,
  digest: string,
  signal: AbortSignal | undefined,
): Promise<SharedVolume | undefined> {
  try {
    const wire = await http.requestJson<SharedVolumeWireResponse>(
      "GET",
      `/shared-volumes/${digest}`,
      { signal },
    );
    return mapSharedVolume(wire);
  } catch (error) {
    if (error instanceof SandboxServiceError && error.status === 404) {
      return undefined;
    }
    throw error;
  }
}

/** True when a publish under `name` would not change the name of `volume`. */
function hasRequestedName(volume: SharedVolume, name: string | undefined): boolean {
  return name === undefined || volume.name === name;
}

/** True when `volume` has a name and a publish under `name` would change it. */
function hasOtherName(volume: SharedVolume, name: string | undefined): boolean {
  return name !== undefined && volume.name !== undefined && volume.name !== name;
}

/** Uploads the tar from memory or disk. `created` is false when the service had the digest. */
async function uploadSharedVolume(
  http: HttpClient,
  digest: string,
  name: string | undefined,
  signal: AbortSignal | undefined,
  payload: Buffer | undefined,
  tarPath: string | undefined,
): Promise<PublishedSharedVolume> {
  const path = `/shared-volumes/${digest}`;
  const params = name === undefined ? undefined : { name };
  const byteLength = payload !== undefined ? payload.byteLength : await readableFileSize(tarPath!);
  const headers = {
    "Content-Type": "application/octet-stream",
    "Content-Length": String(byteLength),
  };

  for (let attempt = 0; ; attempt += 1) {
    try {
      // Retries are handled here so 409 publish_in_progress, 503 reasons and Retry-After
      // apply without double-retrying inside HttpClient.
      const { data, status } =
        payload !== undefined
          ? await http.requestJsonWithStatus<SharedVolumeWireResponse>("PUT", path, {
              data: payload,
              params,
              headers,
              signal,
              retry: "never",
              withoutRequestTimeout: true,
            })
          : await http.uploadStream<SharedVolumeWireResponse>(
              "PUT",
              path,
              () => createReadStream(tarPath!),
              { params, headers, signal, retry: "never" },
            );
      return { created: status === 201, volume: mapSharedVolume(data) };
    } catch (error) {
      const waitMs = publishRetryDelayMs(http, error, attempt, signal);
      if (waitMs === undefined) throw error;
      await delay(waitMs, signal);
      if (signal?.aborted) {
        throw new SandboxServiceError("Request aborted", 0);
      }
    }
  }
}

function publishRetryDelayMs(
  http: HttpClient,
  error: unknown,
  attempt: number,
  signal?: AbortSignal,
): number | undefined {
  if (signal?.aborted) return undefined;
  if (!(error instanceof SandboxServiceError)) return undefined;

  let backoffMs: number | undefined;
  if (error.status === 0 || (error.status === 409 && error.reason === PUBLISH_IN_PROGRESS_REASON)) {
    backoffMs = http.retryBackoffMs(attempt);
  } else if (
    error.status === 429 ||
    (error.status === 503 &&
      (error.reason === NO_CAPACITY_REASON || error.reason === PUBLISH_INTERRUPTED_REASON))
  ) {
    backoffMs = http.retryDelayFor(error, attempt);
  } else {
    return undefined;
  }

  if (backoffMs === undefined) return undefined;
  if (error.retryAfterMs !== undefined) {
    return Math.min(error.retryAfterMs, MAX_RETRY_AFTER_MS);
  }
  return backoffMs;
}

/**
 * Returns the size in bytes of the file at `path`.
 * @throws {Error} the file system error, when the file is missing or not readable
 */
async function readableFileSize(path: string): Promise<number> {
  await access(path, constants.R_OK);
  const { size } = await stat(path);
  return size;
}

function toBuffer(body: Buffer | Uint8Array): Buffer {
  if (Buffer.isBuffer(body)) return body;
  return Buffer.from(body.buffer, body.byteOffset, body.byteLength);
}

function mapSharedVolume(wire: SharedVolumeWireResponse): SharedVolume {
  return {
    digest: wire.digest,
    ...(wire.name !== undefined && { name: wire.name }),
    bytes: wire.bytes,
    tar: {
      entries: wire.tar.entries,
      contentBytes: wire.tar.content_bytes,
      decompressedBytes: wire.tar.decompressed_bytes,
    },
    ...(wire.image !== undefined && { image: wire.image }),
    publishedAt: wire.published_at,
  };
}
