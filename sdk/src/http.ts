import axios, { type AxiosInstance, type Method, isAxiosError, isCancel } from "axios";
import type { Readable } from "node:stream";
import { destroyStreams } from "./code-tasks/multipart";
import { RequestTimeoutError, SandboxServiceError, createErrorFromResponse } from "./errors";
import type { RequestOptions, RetryOptions } from "./types";

/**
 * When to retry a failed request:
 * - `idempotent`: only for idempotent methods, and for any method on a `429`.
 * - `always`: also for other methods, such as a POST that is safe to repeat.
 * - `never`: send the request once, such as for a stream body that cannot be opened again.
 */
export type RetryMode = "never" | "idempotent" | "always";

export interface HttpRequestOptions extends RequestOptions {
  data?: unknown;
  params?: Record<string, string>;
  headers?: Record<string, string>;
  /** Default `idempotent`. */
  retry?: RetryMode;
  /** Honour Retry-After on JSON 503 responses up to this delay. */
  maxRetryAfterMs?: number;
  /** Sets no request timeout, such as for an upload whose duration depends on its size. */
  withoutRequestTimeout?: boolean;
}

interface NormalizedRetryOptions {
  attempts: number;
  baseDelayMs: number;
  maxDelayMs: number;
  retryOnStatuses: Set<number>;
  jitter: boolean;
}

/** Longer than the 4 minutes the service waits for a sandbox create. */
const DEFAULT_REQUEST_TIMEOUT_MS = 300_000;

/** The longest delay of a Node.js timer: a longer one fires after 1 ms. */
const MAX_REQUEST_TIMEOUT_MS = 2_147_483_647;

/**
 * Returns a valid request timeout in milliseconds. 0 means no limit.
 * @throws {Error} when the value is not an integer from 0 to 2147483647
 */
function toRequestTimeoutMs(requestTimeoutMs = DEFAULT_REQUEST_TIMEOUT_MS): number {
  const isValid =
    Number.isInteger(requestTimeoutMs) &&
    requestTimeoutMs >= 0 &&
    requestTimeoutMs <= MAX_REQUEST_TIMEOUT_MS;
  if (!isValid) {
    throw new Error("requestTimeoutMs must be an integer from 0 to 2147483647");
  }
  return requestTimeoutMs;
}

/** The most of an error body that a streamed request reads. */
const MAX_ERROR_BODY_BYTES = 64 * 1024; // 64 KiB

/** @throws {SandboxServiceError} when the signal is aborted */
function failIfAborted(signal: AbortSignal | undefined): void {
  if (signal?.aborted) {
    throw new SandboxServiceError("Request aborted", 0);
  }
}

export class HttpClient {
  private readonly instance: AxiosInstance;
  private readonly retry: NormalizedRetryOptions;
  private readonly requestTimeoutMs: number;

  constructor(baseUrl: string, apiKey?: string, retry?: RetryOptions, requestTimeoutMs?: number) {
    const normalizedBase = baseUrl.replace(/\/+$/, "");
    if (!normalizedBase) {
      throw new Error("Sandbox service URL is not configured");
    }

    this.instance = axios.create({
      baseURL: normalizedBase,
      headers: apiKey ? { "X-Api-Key": apiKey } : {},
      maxRedirects: 0,
    });
    this.retry = {
      attempts: Math.max(0, retry?.attempts ?? 3),
      baseDelayMs: Math.max(0, retry?.baseDelayMs ?? 200),
      maxDelayMs: Math.max(0, retry?.maxDelayMs ?? 10000),
      retryOnStatuses: new Set(retry?.retryOnStatuses ?? [429, 503]),
      jitter: retry?.jitter ?? true,
    };
    this.requestTimeoutMs = toRequestTimeoutMs(requestTimeoutMs);
  }

  async requestJson<T>(method: Method, path: string, options: HttpRequestOptions = {}): Promise<T> {
    const { data } = await this.requestJsonWithStatus<T>(method, path, options);
    return data;
  }

  async requestJsonWithStatus<T>(
    method: Method,
    path: string,
    options: HttpRequestOptions = {},
  ): Promise<{ data: T; status: number }> {
    return this.withRetry(
      async () =>
        this.withinRequestTimeout(options, async (signal) => {
          const response = await this.instance.request<T>({
            method,
            url: path,
            data: options.data,
            params: options.params,
            headers: options.headers,
            signal,
          });
          return { data: response.data, status: response.status };
        }),
      method,
      options.signal,
      options.retry,
      options.maxRetryAfterMs,
    );
  }

  async requestStream(
    method: Method,
    path: string,
    options: HttpRequestOptions = {},
  ): Promise<{ stream: Readable; status: number }> {
    return this.withRetry(
      async () => {
        const response = await this.instance.request<Readable>({
          method,
          url: path,
          data: options.data,
          params: options.params,
          headers: options.headers,
          signal: options.signal,
          responseType: "stream",
          validateStatus: () => true,
        });

        if (response.status >= 300) {
          const body = await this.drainStream(response.data);
          throw createErrorFromResponse(response.status, this.tryParseJson(body), response.headers);
        }

        return { stream: response.data, status: response.status };
      },
      method,
      options.signal,
      options.retry,
    );
  }

  async requestBuffer(
    method: Method,
    path: string,
    options: Omit<HttpRequestOptions, "data"> = {},
  ): Promise<Buffer> {
    return this.withRetry(
      async () =>
        this.withinRequestTimeout(options, async (signal) => {
          const response = await this.instance.request<ArrayBuffer>({
            method,
            url: path,
            params: options.params,
            headers: options.headers,
            signal,
            responseType: "arraybuffer",
            validateStatus: () => true,
          });

          const body = Buffer.from(response.data);
          if (response.status >= 300) {
            throw createErrorFromResponse(
              response.status,
              this.tryParseJson(body.toString("utf-8")),
              response.headers,
            );
          }

          return body;
        }),
      method,
      options.signal,
      options.retry,
    );
  }

  async requestVoid(method: Method, path: string, options: HttpRequestOptions = {}): Promise<void> {
    return this.withRetry(
      async () =>
        this.withinRequestTimeout(options, async (signal) => {
          await this.instance.request({
            method,
            url: path,
            data: options.data,
            params: options.params,
            headers: options.headers,
            signal,
          });
        }),
      method,
      options.signal,
      options.retry,
    );
  }

  /**
   * Sends a new stream from `openBody` as the request body of each attempt, and
   * destroys it when the attempt ends. No request timeout applies.
   * @throws {SandboxServiceError} before `openBody` is called, when the signal is aborted
   */
  async uploadStream<T>(
    method: Method,
    path: string,
    openBody: () => Readable,
    options: Omit<HttpRequestOptions, "data" | "withoutRequestTimeout"> = {},
  ): Promise<{ data: T; status: number }> {
    return this.withRetry(
      async () => {
        failIfAborted(options.signal);
        const body = openBody();
        try {
          const response = await this.instance.request<T>({
            method,
            url: path,
            data: body,
            params: options.params,
            headers: options.headers,
            signal: options.signal,
          });
          return { data: response.data, status: response.status };
        } finally {
          destroyStreams([body]);
        }
      },
      method,
      options.signal,
      options.retry,
    );
  }

  /**
   * Runs one attempt of a request with a signal that also aborts at the request
   * timeout, unless the request opts out. The timeout covers the whole response, so
   * it is not for stream responses.
   * @throws {RequestTimeoutError} when the timeout aborted the attempt
   */
  private async withinRequestTimeout<T>(
    { signal, withoutRequestTimeout }: Pick<HttpRequestOptions, "signal" | "withoutRequestTimeout">,
    send: (signal: AbortSignal | undefined) => Promise<T>,
  ): Promise<T> {
    if (withoutRequestTimeout || this.requestTimeoutMs === 0) return send(signal);
    const timeout = new AbortController();
    const timer = setTimeout(() => timeout.abort(), this.requestTimeoutMs);
    try {
      return await send(signal ? AbortSignal.any([signal, timeout.signal]) : timeout.signal);
    } catch (error) {
      if (isCancel(error) && timeout.signal.aborted && !signal?.aborted) {
        throw new RequestTimeoutError(this.requestTimeoutMs);
      }
      throw error;
    } finally {
      clearTimeout(timer);
    }
  }

  private toServiceError(error: unknown): SandboxServiceError {
    if (error instanceof SandboxServiceError) return error;

    if (isAxiosError(error) && error.response) {
      return createErrorFromResponse(
        error.response.status,
        error.response.data,
        error.response.headers,
      );
    }

    const message = error instanceof Error ? error.message : "Unknown sandbox service error";
    return new SandboxServiceError(message, 0);
  }

  private async withRetry<T>(
    operation: () => Promise<T>,
    method: Method,
    signal?: AbortSignal,
    mode: RetryMode = "idempotent",
    maxRetryAfterMs?: number,
  ): Promise<T> {
    let attempt = 0;
    while (true) {
      try {
        return await operation();
      } catch (error) {
        const serviceError = this.toServiceError(error);
        if (!this.shouldRetry(serviceError, attempt, method, signal, mode)) {
          throw serviceError;
        }

        const delayMs =
          serviceError.status === 503 &&
          serviceError.retryAfterMs !== undefined &&
          maxRetryAfterMs !== undefined
            ? Math.min(serviceError.retryAfterMs, maxRetryAfterMs)
            : this.retryDelayMs(attempt);
        await this.sleep(delayMs, signal);
        attempt += 1;
      }
    }
  }

  /**
   * Delay before retry `attempt` (0-based) of a request that failed with `error`, or
   * undefined when the retry policy says to stop. For callers that loop over a request
   * this client does not retry on its own, such as a POST that is safe to repeat after a
   * particular status.
   */
  retryDelayFor(error: SandboxServiceError, attempt: number): number | undefined {
    if (!this.retry.retryOnStatuses.has(error.status)) return undefined;
    return this.retryBackoffMs(attempt);
  }

  /** Backoff delay for retry `attempt` (0-based), or undefined when `attempts` is exhausted. */
  retryBackoffMs(attempt: number): number | undefined {
    if (attempt >= this.retry.attempts) return undefined;
    return this.retryDelayMs(attempt);
  }

  private shouldRetry(
    error: SandboxServiceError,
    attempt: number,
    method: Method,
    signal: AbortSignal | undefined,
    mode: RetryMode,
  ): boolean {
    if (mode === "never") return false;
    if (signal?.aborted) return false;
    if (attempt >= this.retry.attempts) return false;
    // The service's request limits refuse a request before it reaches the sandbox,
    // so a 429 is safe to repeat whatever the method.
    if (error.status === 429) return this.retry.retryOnStatuses.has(429);
    if (mode === "idempotent" && !this.isMethodIdempotent(method)) return false;
    if (error.status === 0) return true;
    return this.retry.retryOnStatuses.has(error.status);
  }

  private isMethodIdempotent(method: Method): boolean {
    const m = String(method).toUpperCase();
    return m === "GET" || m === "HEAD" || m === "OPTIONS" || m === "PUT" || m === "DELETE";
  }

  /** Exponential backoff with optional jitter, never past maxDelayMs. */
  private retryDelayMs(attempt: number): number {
    const base = this.retry.baseDelayMs * 2 ** attempt;
    const capped = Math.min(base, this.retry.maxDelayMs);
    if (!this.retry.jitter) return capped;
    const factor = 0.5 + Math.random(); // [0.5, 1.5)
    return Math.min(Math.floor(capped * factor), this.retry.maxDelayMs);
  }

  private sleep(ms: number, signal?: AbortSignal): Promise<void> {
    if (ms <= 0) return Promise.resolve();
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        signal?.removeEventListener("abort", onAbort);
        resolve();
      }, ms);
      const onAbort = () => {
        clearTimeout(timer);
        signal?.removeEventListener("abort", onAbort);
        reject(new SandboxServiceError("Request aborted", 0));
      };
      if (signal) {
        signal.addEventListener("abort", onAbort);
      }
    });
  }

  /** Returns at most MAX_ERROR_BODY_BYTES of `stream`, then destroys it. */
  private async drainStream(stream: Readable): Promise<string> {
    const chunks: Buffer[] = [];
    let size = 0;
    for await (const chunk of stream) {
      const buffer = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
      chunks.push(buffer.subarray(0, MAX_ERROR_BODY_BYTES - size));
      size += buffer.length;
      if (size >= MAX_ERROR_BODY_BYTES) {
        stream.destroy();
        break;
      }
    }
    return Buffer.concat(chunks).toString("utf-8");
  }

  private tryParseJson(text: string): unknown {
    try {
      return JSON.parse(text);
    } catch {
      return text;
    }
  }
}
