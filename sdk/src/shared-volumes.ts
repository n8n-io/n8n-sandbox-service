import { createHash } from "node:crypto";
import { delay } from "./delay";
import { SandboxServiceError } from "./errors";
import type { HttpClient } from "./http";
import type {
  ListSharedVolumesOptions,
  PublishSharedVolumeOptions,
  PublishSharedVolumeResult,
  SharedVolume,
  SharedVolumeWire,
} from "./types";

const SHARED_VOLUME_DIGEST_PATTERN = /^sha256:[0-9a-f]{64}$/;
const PUBLISH_IN_PROGRESS_REASON = "publish_in_progress";
const NO_CAPACITY_REASON = "no_capacity";
const PUBLISH_INTERRUPTED_REASON = "publish_interrupted";
// The service sends Retry-After: 30; cap at 60 s so a bad header cannot stall indefinitely.
const MAX_RETRY_AFTER_MS = 60_000;

export async function publishSharedVolume(
  http: HttpClient,
  options: PublishSharedVolumeOptions,
): Promise<PublishSharedVolumeResult> {
  const payload = toBuffer(options.body);
  const computedDigest = `sha256:${createHash("sha256").update(payload).digest("hex")}`;
  if (options.digest !== undefined && options.digest !== computedDigest) {
    throw new Error(
      `Shared volume digest mismatch: expected ${options.digest}, computed ${computedDigest}`,
    );
  }

  const path = `/shared-volumes/${computedDigest}`;
  const params = options.name !== undefined ? { name: options.name } : undefined;
  const headers = {
    "Content-Type": "application/octet-stream",
    "Content-Length": String(payload.byteLength),
  };

  for (let attempt = 0; ; attempt += 1) {
    try {
      const { data, status } = await http.requestJsonWithStatus<SharedVolumeWire>("PUT", path, {
        data: payload,
        params,
        headers,
        signal: options.signal,
        // Retries are handled here so 409 publish_in_progress, 503 reasons and Retry-After
        // apply without double-retrying inside HttpClient.
        retry: "never",
      });
      return {
        volume: mapSharedVolume(data),
        created: status === 201,
      };
    } catch (error) {
      const waitMs = publishRetryDelayMs(http, error, attempt, options.signal);
      if (waitMs === undefined) throw error;
      await delay(waitMs, options.signal);
      if (options.signal?.aborted) {
        throw new SandboxServiceError("Request aborted", 0);
      }
    }
  }
}

export async function getSharedVolume(http: HttpClient, digest: string): Promise<SharedVolume> {
  const response = await http.requestJson<SharedVolumeWire>("GET", sharedVolumePath(digest));
  return mapSharedVolume(response);
}

export async function listSharedVolumes(
  http: HttpClient,
  options?: ListSharedVolumesOptions,
): Promise<SharedVolume[]> {
  const params = options?.name !== undefined ? { name: options.name } : undefined;
  const response = await http.requestJson<SharedVolumeWire[]>("GET", "/shared-volumes", { params });
  return response.map(mapSharedVolume);
}

/** Deletes a shared volume. Treats 404 as success so retries after a dropped 204 stay idempotent. */
export async function deleteSharedVolume(http: HttpClient, digest: string): Promise<void> {
  try {
    await http.requestVoid("DELETE", sharedVolumePath(digest));
  } catch (error) {
    if (error instanceof SandboxServiceError && error.status === 404) return;
    throw error;
  }
}

function sharedVolumePath(digest: string): string {
  if (!SHARED_VOLUME_DIGEST_PATTERN.test(digest)) {
    throw new Error(
      `Invalid shared volume digest "${digest}": expected sha256:<64 lowercase hex digits>`,
    );
  }
  return `/shared-volumes/${digest}`;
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

function toBuffer(body: Buffer | Uint8Array): Buffer {
  if (Buffer.isBuffer(body)) return body;
  return Buffer.from(body.buffer, body.byteOffset, body.byteLength);
}

function mapSharedVolume(wire: SharedVolumeWire): SharedVolume {
  const volume: SharedVolume = {
    digest: wire.digest,
    bytes: wire.bytes,
    tar: {
      entries: wire.tar.entries,
      contentBytes: wire.tar.content_bytes,
      decompressedBytes: wire.tar.decompressed_bytes,
    },
    publishedAt: wire.published_at,
  };
  if (wire.name !== undefined) volume.name = wire.name;
  if (wire.image !== undefined) {
    volume.image = {
      bytes: wire.image.bytes,
      digest: wire.image.digest,
    };
  }
  return volume;
}
