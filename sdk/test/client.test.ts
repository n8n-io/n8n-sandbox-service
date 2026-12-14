import { gunzipSync } from "node:zlib";
import { describe, expect, it, vi, beforeEach } from "vitest";
import { SandboxClient } from "../src/client.js";
import { EgressMismatchError, SandboxServiceError } from "../src/errors.js";
import { HttpClient } from "../src/http.js";

vi.mock("../src/http.js", () => {
  const MockHttpClient = vi.fn(function (this: Record<string, unknown>) {
    this.requestJson = vi.fn();
    this.requestVoid = vi.fn();
    this.requestBuffer = vi.fn();
    this.requestStream = vi.fn();
  });
  return { HttpClient: MockHttpClient };
});

function getMockHttp(client: SandboxClient): {
  requestJson: ReturnType<typeof vi.fn>;
  requestVoid: ReturnType<typeof vi.fn>;
  requestBuffer: ReturnType<typeof vi.fn>;
} {
  return (client as unknown as { http: Record<string, ReturnType<typeof vi.fn>> }).http;
}

describe("SandboxClient", () => {
  let client: SandboxClient;

  beforeEach(() => {
    vi.clearAllMocks();
    client = new SandboxClient({ baseUrl: "http://localhost:8080", apiKey: "test-key" });
  });

  it("constructs HttpClient with options", () => {
    expect(HttpClient).toHaveBeenCalledWith(
      "http://localhost:8080",
      "test-key",
      undefined,
      undefined,
    );
  });

  it("passes requestTimeoutMs to HttpClient", () => {
    new SandboxClient({ baseUrl: "http://localhost:8080", requestTimeoutMs: 1500 });
    expect(HttpClient).toHaveBeenLastCalledWith(
      "http://localhost:8080",
      undefined,
      undefined,
      1500,
    );
  });

  it("passes retry options to HttpClient", () => {
    new SandboxClient({
      baseUrl: "http://localhost:8080",
      apiKey: "test-key",
      retry: { attempts: 3, baseDelayMs: 50, jitter: false },
    });
    expect(HttpClient).toHaveBeenLastCalledWith(
      "http://localhost:8080",
      "test-key",
      expect.objectContaining({ attempts: 3, baseDelayMs: 50, jitter: false }),
      undefined,
    );
  });

  it("createSandbox sends POST /sandboxes", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "public",
    });

    const result = await client.createSandbox({ egress: "public" });

    // Only the egress mode goes on the wire; an anonymous create is never retry-safe.
    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: { egress: "public" },
      retry: "idempotent",
    });
    expect(result).toEqual({
      id: "abc",
      status: "running",
      createdAt: 1000,
      lastActiveAt: 1000,
      ephemeral: false,
      egress: "public",
    });
  });

  it("createSandbox with egress none sends the mode and maps it back", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "none",
    });

    const result = await client.createSandbox({ egress: "none" });

    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: { egress: "none" },
      retry: "idempotent",
    });
    expect(result.egress).toBe("none");
  });

  it("createSandbox with ephemeral sends the flag without marking the POST retry-safe", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: true,
      egress: "public",
    });

    const result = await client.createSandbox({ ephemeral: true, egress: "public" });

    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: { ephemeral: true, egress: "public" },
      retry: "idempotent",
    });
    expect(result.ephemeral).toBe(true);
  });

  it("createSandbox with id and ephemeral stays retry-safe", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "11111111-1111-4111-8111-111111111111",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: true,
      egress: "public",
    });

    await client.createSandbox({
      id: "11111111-1111-4111-8111-111111111111",
      ephemeral: true,
      egress: "public",
    });

    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: { id: "11111111-1111-4111-8111-111111111111", ephemeral: true, egress: "public" },
      retry: "always",
    });
  });

  it("createSandbox rejects a sandbox whose egress is not the one requested", async () => {
    const mock = getMockHttp(client);
    const record = { id: "abc", status: "running", created_at: 1000, last_active_at: 1000 };

    // No mode reported (old API): only public can be trusted.
    mock.requestJson.mockResolvedValue(record);
    await expect(client.createSandbox({ egress: "public" })).resolves.toMatchObject({
      egress: "public",
    });
    const err = await client.createSandbox({ egress: "none" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(EgressMismatchError);
    expect(err).toMatchObject({ sandboxId: "abc", requested: "none", actual: "public" });

    // An API that answers a reconnect with the sandbox's own, different mode.
    mock.requestJson.mockResolvedValue({ ...record, egress: "none" });
    await expect(client.createSandbox({ id: "abc", egress: "public" })).rejects.toBeInstanceOf(
      EgressMismatchError,
    );
  });

  it("maps missing ephemeral and egress fields to their pre-flag values", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
    });

    const result = await client.getSandbox("abc");

    expect(result.ephemeral).toBe(false);
    expect(result.egress).toBe("public");
  });

  it("creates or reuses a caller-supplied sandbox ID", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "11111111-1111-4111-8111-111111111111",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "public",
    });

    const result = await client.createSandbox({
      id: "11111111-1111-4111-8111-111111111111",
      egress: "public",
    });

    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: { id: "11111111-1111-4111-8111-111111111111", egress: "public" },
      retry: "always",
    });
    expect(result.id).toBe("11111111-1111-4111-8111-111111111111");
  });

  it("getSandbox sends GET /sandboxes/{id}", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "xyz",
      status: "running",
      created_at: 2000,
      last_active_at: 2000,
      ephemeral: false,
    });

    const result = await client.getSandbox("xyz");

    expect(mock.requestJson).toHaveBeenCalledWith("GET", "/sandboxes/xyz", { signal: undefined });
    expect(result.id).toBe("xyz");
    // A service from before ownership was reported leaves the field out entirely.
    expect("tenantId" in result).toBe(false);
  });

  it("maps tenant_id to tenantId when the service reports it", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "xyz",
      status: "running",
      created_at: 2000,
      last_active_at: 2000,
      ephemeral: false,
      egress: "public",
      tenant_id: "0f0e0d0c-0000-4000-8000-000000000001",
    });

    const result = await client.getSandbox("xyz");

    expect(result.tenantId).toBe("0f0e0d0c-0000-4000-8000-000000000001");
    expect("volumes" in result).toBe(false);
  });

  it("createSandbox sends volumes and maps attached and left-out volumes back", async () => {
    const mock = getMockHttp(client);
    const digest = "sha256:" + "a".repeat(64);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "public",
      volumes: [
        {
          name: "assistant",
          digest,
          scope: "shared",
          mount_path: "/mnt/assistant",
          optional: false,
          attached: true,
        },
        {
          name: "missing",
          mount_path: "/mnt/missing",
          optional: true,
          attached: false,
          reason: "not_found",
        },
      ],
    });

    const result = await client.createSandbox({
      egress: "public",
      volumes: [
        { name: "assistant", mountPath: "/mnt/assistant" },
        { digest, mountPath: "/mnt/missing", optional: true },
      ],
    });

    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: {
        egress: "public",
        volumes: [
          { name: "assistant", mount_path: "/mnt/assistant" },
          { digest, mount_path: "/mnt/missing", optional: true },
        ],
      },
      retry: "idempotent",
    });
    expect(result.volumes).toEqual([
      {
        name: "assistant",
        digest,
        scope: "shared",
        mountPath: "/mnt/assistant",
        optional: false,
        attached: true,
      },
      {
        name: "missing",
        mountPath: "/mnt/missing",
        optional: true,
        attached: false,
        reason: "not_found",
      },
    ]);
    expect("reason" in result.volumes![0]!).toBe(false);
    expect("scope" in result.volumes![1]!).toBe(false);
  });

  it("createSandbox keeps an explicit empty volumes list and getSandbox maps volumes", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "public",
    });

    await client.createSandbox({ id: "abc", egress: "public", volumes: [] });

    expect(mock.requestJson).toHaveBeenCalledWith("POST", "/sandboxes", {
      data: { id: "abc", egress: "public", volumes: [] },
      retry: "always",
    });

    const digest = "sha256:" + "b".repeat(64);
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "public",
      volumes: [
        {
          name: "assistant",
          digest,
          scope: "shared",
          mount_path: "/mnt/assistant",
          optional: true,
          attached: true,
        },
      ],
    });
    const fetched = await client.getSandbox("abc");
    expect(fetched.volumes).toEqual([
      {
        name: "assistant",
        digest,
        scope: "shared",
        mountPath: "/mnt/assistant",
        optional: true,
        attached: true,
      },
    ]);

    // An attached volume missing digest or scope fails instead of fabricating empty strings.
    mock.requestJson.mockResolvedValue({
      id: "abc",
      status: "running",
      created_at: 1000,
      last_active_at: 1000,
      ephemeral: false,
      egress: "public",
      volumes: [
        { name: "assistant", mount_path: "/mnt/assistant", optional: true, attached: true },
      ],
    });
    await expect(client.getSandbox("abc")).rejects.toThrow("without digest or scope");
  });

  it("deleteSandbox sends DELETE /sandboxes/{id}", async () => {
    const mock = getMockHttp(client);
    mock.requestVoid.mockResolvedValue(undefined);

    await client.deleteSandbox("abc");

    expect(mock.requestVoid).toHaveBeenCalledWith("DELETE", "/sandboxes/abc", {
      signal: undefined,
    });
  });

  it("deleteSandbox treats 404 as success", async () => {
    const mock = getMockHttp(client);
    mock.requestVoid.mockRejectedValue(new SandboxServiceError("sandbox not found", 404));

    await expect(client.deleteSandbox("abc")).resolves.toBeUndefined();
  });

  it("readFile sends GET /sandboxes/{id}/files/content", async () => {
    const mock = getMockHttp(client);
    mock.requestBuffer.mockResolvedValue(Buffer.from("file content"));

    const result = await client.readFile("abc", "/test.txt");

    expect(mock.requestBuffer).toHaveBeenCalledWith("GET", "/sandboxes/abc/files/content", {
      params: { path: "/test.txt" },
    });
    expect(result.toString()).toBe("file content");
  });

  it("writeFile sends PUT /sandboxes/{id}/files", async () => {
    const mock = getMockHttp(client);
    mock.requestVoid.mockResolvedValue(undefined);

    await client.writeFile("abc", "/test.txt", "hello");

    expect(mock.requestVoid).toHaveBeenCalledWith(
      "PUT",
      "/sandboxes/abc/files",
      expect.objectContaining({
        params: { path: "/test.txt", overwrite: "true" },
        headers: { "Content-Type": "application/octet-stream" },
      }),
    );
  });

  it("writeFiles sends one gzipped archive to POST /sandboxes/{id}/files/archive", async () => {
    const mock = getMockHttp(client);
    mock.requestVoid.mockResolvedValue(undefined);

    await client.writeFiles("abc", [
      { path: "/home/user/a.txt", content: "a" },
      { path: "/home/user/b.txt", content: Buffer.from("b") },
    ]);

    expect(mock.requestVoid).toHaveBeenCalledTimes(1);
    const [method, path, options] = mock.requestVoid.mock.calls[0];
    expect(method).toBe("POST");
    expect(path).toBe("/sandboxes/abc/files/archive");
    expect(options).toMatchObject({
      params: { path: "/" },
      headers: { "Content-Type": "application/gzip" },
      retry: "always",
      withoutRequestTimeout: true,
    });
    // Each one-byte file takes a 512-byte header and one 512-byte data block.
    const tar = gunzipSync(options.data);
    const name = (offset: number) =>
      tar
        .subarray(offset, offset + 100)
        .toString()
        .split("\0")[0];
    expect(name(0)).toBe("home/user/a.txt");
    expect(tar.subarray(512, 513).toString()).toBe("a");
    expect(name(1024)).toBe("home/user/b.txt");
    expect(tar.subarray(1536, 1537).toString()).toBe("b");
  });

  it.each([
    { kind: "multibyte string", content: "héllo ✓", bytes: Buffer.from("héllo ✓", "utf-8") },
    {
      kind: "Uint8Array",
      content: new Uint8Array([0, 1, 2, 255]),
      bytes: Buffer.from([0, 1, 2, 255]),
    },
  ])("writeFiles archives $kind content as its bytes", async ({ content, bytes }) => {
    const mock = getMockHttp(client);
    mock.requestVoid.mockResolvedValue(undefined);

    await client.writeFiles("abc", [{ path: "/f", content }]);

    const tar = gunzipSync(mock.requestVoid.mock.calls[0][2].data);
    const size = parseInt(tar.subarray(124, 136).toString().split("\0")[0], 8);
    expect(size).toBe(bytes.length);
    expect(tar.subarray(512, 512 + size).equals(bytes)).toBe(true);
  });

  it("listFiles sends GET /sandboxes/{id}/files with params", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue([
      { name: "a.ts", size: 100, is_dir: false, type: "file", mod_time: "2024-01-01T00:00:00Z" },
    ]);

    const result = await client.listFiles("abc", {
      path: "/src",
      recursive: true,
      extension: ".ts",
    });

    expect(mock.requestJson).toHaveBeenCalledWith("GET", "/sandboxes/abc/files", {
      params: { path: "/src", recursive: "true", extension: ".ts" },
    });
    expect(result).toEqual([
      { name: "a.ts", size: 100, isDir: false, type: "file", modTime: "2024-01-01T00:00:00Z" },
    ]);
  });

  it("stat sends GET /sandboxes/{id}/stat", async () => {
    const mock = getMockHttp(client);
    mock.requestJson.mockResolvedValue({
      name: "file.txt",
      path: "/home/file.txt",
      type: "file",
      size: 512,
      created_at: "2024-01-01T00:00:00Z",
      modified_at: "2024-01-01T00:00:00Z",
    });

    const result = await client.stat("abc", "/home/file.txt");

    expect(result).toEqual({
      name: "file.txt",
      path: "/home/file.txt",
      type: "file",
      size: 512,
      createdAt: "2024-01-01T00:00:00Z",
      modifiedAt: "2024-01-01T00:00:00Z",
    });
  });
});
