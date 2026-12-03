import axios, { type AxiosInstance, type Method, isAxiosError } from "axios";
import type { Readable } from "node:stream";
import { SandboxServiceError, createErrorFromResponse } from "./errors";
import type { RetryOptions } from "./types";

/**
 * When to retry a failed request:
 * - `idempotent`: only for idempotent methods, and for any method on a `429`.
 * - `always`: also for other methods, such as a POST that is safe to repeat.
 * - `never`: send the request once, such as for a stream body.
 */
export type RetryMode = "never" | "idempotent" | "always";

export interface RequestOptions {
  data?: unknown;
  params?: Record<string, string>;
  headers?: Record<string, string>;
  signal?: AbortSignal;
  /** Default `idempotent`. */
  retry?: RetryMode;
}

interface NormalizedRetryOptions {
  attempts: number;
  baseDelayMs: number;
  maxDelayMs: number;
  retryOnStatuses: Set<number>;
  jitter: boolean;
}

export class HttpClient {
  private readonly instance: AxiosInstance;
  private readonly retry: NormalizedRetryOptions;

  constructor(baseUrl: string, apiKey?: string, retry?: RetryOptions) {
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
  }

  async requestJson<T>(method: Method, path: string, options: RequestOptions = {}): Promise<T> {
    const { data } = await this.requestJsonWithStatus<T>(method, path, options);
    return data;
  }

  async requestJsonWithStatus<T>(
    method: Method,
    path: string,
    options: RequestOptions = {},
  ): Promise<{ data: T; status: number }> {
    return this.withRetry(
      async () => {
        const response = await this.instance.request<T>({
          method,
          url: path,
          data: options.data,
          params: options.params,
          headers: options.headers,
          signal: options.signal,
        });
        return { data: response.data, status: response.status };
      },
      method,
      options.signal,
      options.retry,
    );
  }

  async requestStream(
    method: Method,
    path: string,
    options: RequestOptions = {},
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
    options: Omit<RequestOptions, "data"> = {},
  ): Promise<Buffer> {
    return this.withRetry(
      async () => {
        const response = await this.instance.request<ArrayBuffer>({
          method,
          url: path,
          params: options.params,
          headers: options.headers,
          signal: options.signal,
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
      },
      method,
      options.signal,
      options.retry,
    );
  }

  async requestVoid(method: Method, path: string, options: RequestOptions = {}): Promise<void> {
    return this.withRetry(
      async () => {
        await this.instance.request({
          method,
          url: path,
          data: options.data,
          params: options.params,
          headers: options.headers,
          signal: options.signal,
        });
      },
      method,
      options.signal,
      options.retry,
    );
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

        const delayMs = this.retryDelayMs(attempt);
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

  private async drainStream(stream: Readable): Promise<string> {
    const chunks: Buffer[] = [];
    for await (const chunk of stream) {
      chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk));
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
