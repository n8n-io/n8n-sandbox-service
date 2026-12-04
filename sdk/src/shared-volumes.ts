import { constants, createReadStream } from "node:fs";
import { access, stat } from "node:fs/promises";
import { SandboxServiceError } from "./errors";
import type { HttpClient } from "./http";
import type {
  PublishSharedVolumeOptions,
  PublishedSharedVolume,
  SharedVolume,
  SharedVolumeWireResponse,
} from "./types";

const DIGEST_PATTERN = /^sha256:[0-9a-f]{64}$/;

/** The message of the service for the reason `name_mismatch`. */
const NAME_MISMATCH_MESSAGE =
  "this shared volume has another name; delete it to publish it under a new one";

/**
 * Publishes the tar at `options.tarPath` as a shared volume, unless the service
 * already has the digest under `options.name`.
 * @throws {Error} when the digest is not `sha256:` and 64 lowercase hex digits
 * @throws {SandboxServiceError} with reason `name_mismatch` when the service has the digest under another name
 */
export async function publishSharedVolume(
  http: HttpClient,
  options: PublishSharedVolumeOptions,
): Promise<PublishedSharedVolume> {
  const { digest, name, signal } = options;
  checkDigest(digest);

  // The service answers a publish of a known digest without reading the body.
  // So ask first, and do not start an upload that it would drop.
  const published = await findSharedVolume(http, digest, signal);
  if (published && hasOtherName(published, name)) {
    throw new SandboxServiceError(NAME_MISMATCH_MESSAGE, 409, 409, "name_mismatch");
  }
  if (published && hasRequestedName(published, name)) {
    return { created: false, volume: published };
  }
  return uploadSharedVolume(http, options);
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

/** Streams the tar to the service. `created` is false when the service had the digest. */
async function uploadSharedVolume(
  http: HttpClient,
  { digest, name, tarPath, signal }: PublishSharedVolumeOptions,
): Promise<PublishedSharedVolume> {
  const size = await readableFileSize(tarPath);
  const { data, status } = await http.uploadStream<SharedVolumeWireResponse>(
    "PUT",
    `/shared-volumes/${digest}`,
    () => createReadStream(tarPath),
    {
      params: name === undefined ? undefined : { name },
      headers: { "Content-Type": "application/octet-stream", "Content-Length": String(size) },
      signal,
    },
  );
  return { created: status === 201, volume: mapSharedVolume(data) };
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
