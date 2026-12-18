import { expect } from "vitest";
import { taskApiV1Contract, type TaskApiClient, type TaskEvent } from "../src/v1.js";

async function* readEvents(response: Response): AsyncGenerator<TaskEvent> {
  if (!response.body) throw new Error("Missing task stream");
  let pending = "";
  for await (const chunk of response.body.pipeThrough(new TextDecoderStream())) {
    const lines = (pending + chunk).split("\n");
    pending = lines.pop()!;
    for (const line of lines) yield JSON.parse(line);
  }
  expect(pending, "unterminated NDJSON event").toBe("");
}

function httpClient(): TaskApiClient {
  const url = process.env.SANDBOX_URL ?? "http://localhost:8080";
  const key = process.env.SANDBOX_API_KEY;
  if (!key) throw new Error("Set SANDBOX_API_KEY for the test stack");
  const headers = { "X-Api-Key": key };

  async function request(path: string, options: RequestInit) {
    const response = await fetch(`${url}/code/sandboxes${path}`, {
      ...options,
      headers: { ...headers, ...options.headers },
      redirect: "error",
      signal: AbortSignal.timeout(45_000),
    });
    if (!response.ok) {
      const text = await response.text();
      const body = response.headers.get("content-type")?.includes("application/json")
        ? JSON.parse(text)
        : {};
      throw Object.assign(new Error(`${options.method} ${path}: ${response.status} ${text}`), {
        status: response.status,
        code: body.code,
        reason: body.reason,
      });
    }
    return response;
  }

  return {
    async createSandbox(settings) {
      const response = await request("", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(settings),
      });
      const sandbox = await response.json();
      expect(response.status).toBe(sandbox.created ? 201 : 200);
      return sandbox;
    },
    async deleteByName(name, gracePeriodSeconds = 0) {
      const path = `/names/${encodeURIComponent(name)}?gracePeriodSeconds=${gracePeriodSeconds}`;
      try {
        const response = await request(path, { method: "DELETE" });
        expect(response.status).toBe(gracePeriodSeconds ? 202 : 204);
      } catch (error) {
        if (!gracePeriodSeconds && error instanceof Error && "status" in error) {
          if (error.status === 404) return;
        }
        throw error;
      }
    },
    async submit(id, { taskId, timeoutMs, code }) {
      const body = new FormData();
      body.append(
        "spec",
        new Blob([JSON.stringify({ taskId, timeoutMs })], { type: "application/json" }),
      );
      body.append("input", new Blob([JSON.stringify({ code })]), "task.json");
      const response = await request(`/${encodeURIComponent(id)}/tasks`, { method: "POST", body });
      expect(response.status).toBe(200);
      expect(response.headers.get("content-type")?.split(";")[0]).toBe("application/x-ndjson");
      return readEvents(response);
    },
    async cancel(id, taskId) {
      const response = await request(
        `/${encodeURIComponent(id)}/tasks/${encodeURIComponent(taskId)}`,
        { method: "DELETE" },
      );
      expect(response.status).toBe(202);
    },
  };
}

taskApiV1Contract(httpClient, process.env.SANDBOX_RUNTIME_VERSION ?? "0.0.0-e2e");
