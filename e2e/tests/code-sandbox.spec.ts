import { createHash, randomUUID } from 'node:crypto';
import { createReadStream } from 'node:fs';
import { test, expect } from '@playwright/test';
import { SandboxServiceError, type CodeTaskEvent } from '@n8n/sandbox-client';
import { adminClient } from './helpers';
import { DOCKER_ONLY } from './tags';

// Runs against the code base image and the e2e-only runtime volume
// (e2e/code-runtime). Its runtime runs the `code` of task.json as an async
// function body with `require` and `console`, and puts {result, console} in
// result.json. e2e/run.sh and e2e/run-firecracker.sh build the volume and
// enable code sandboxes on the runner. e2e/run.sh also sets the limits checked
// here.

// Without the variables, the API and runner defaults apply.
const CPU_PERCENT = Number(process.env.E2E_CODE_CPU_PERCENT || '100');
const MAX_MEMORY_MB = Number(process.env.E2E_CODE_MAX_MEMORY_MB || '1024');
const MEMORY_MB = 384;
const RUNTIME_VERSION = '0.0.0-e2e';

const TASK_TIMEOUT_MS = 30_000;

const client = adminClient();
const created: string[] = [];

async function createCodeSandbox(memoryMb = MEMORY_MB): Promise<string> {
  const sandbox = await client.createCodeSandbox({
    name: `e2e-${randomUUID()}`,
    runtime: 'n8n-js',
    runtimeVersion: RUNTIME_VERSION,
    maxConcurrency: 1,
    memoryMb,
  });
  expect(sandbox.created).toBe(true);
  expect(sandbox.limits).toMatchObject({ maxConcurrency: 1, memoryMb });
  created.push(sandbox.id);
  return sandbox.id;
}

// The base image has no runtime. The create attaches the runtime volume of its
// version, and the daemon starts the test runtime from it.
async function publishRuntimeVolume(): Promise<void> {
  const tarPath = process.env.E2E_CODE_RUNTIME_TAR;
  if (!tarPath) {
    throw new Error('E2E_CODE_RUNTIME_TAR is not set (e2e/run.sh and e2e/run-firecracker.sh set it)');
  }
  const name = `code-runtime-n8n-js-${RUNTIME_VERSION}`;
  const digest = await sha256Digest(tarPath);
  await deleteOtherVolumes(name, digest);
  await client.publishSharedVolume({ name, digest, tarPath });
}

// A name has one volume. An API that keeps its data between runs can hold the
// tar of an older build under the name.
async function deleteOtherVolumes(name: string, digest: string): Promise<void> {
  const volumes = await client.listSharedVolumes({ name });
  for (const volume of volumes.filter((v) => v.digest !== digest)) {
    await client.deleteSharedVolume(volume.digest);
  }
}

async function sha256Digest(path: string): Promise<string> {
  const hash = createHash('sha256');
  for await (const chunk of createReadStream(path)) {
    hash.update(chunk);
  }
  return `sha256:${hash.digest('hex')}`;
}

async function runTask(sandboxId: string, code: string): Promise<CodeTaskEvent> {
  const taskId = `t_${randomUUID().replace(/-/g, '')}`;
  const events = await client.runCodeTask(sandboxId, {
    spec: { taskId, timeoutMs: TASK_TIMEOUT_MS },
    taskInput: JSON.stringify({ code }),
  });
  for await (const event of events) {
    if (event.type === 'done' || event.type === 'error') {
      expect(event.taskId).toBe(taskId);
      return event;
    }
  }
  throw new Error('task stream ended without a terminal event');
}

// Reads the sandbox's cgroup limits, on cgroup v2 or v1.
const READ_LIMITS = `
  const fs = require('node:fs');
  const read = (path) => { try { return fs.readFileSync(path, 'utf8').trim(); } catch { return null; } };
  const memoryMax = read('/sys/fs/cgroup/memory.max');
  if (memoryMax !== null) {
    const [quota, period] = read('/sys/fs/cgroup/cpu.max').split(' ');
    return { memoryBytes: Number(memoryMax), cpuQuota: Number(quota), cpuPeriod: Number(period) };
  }
  return {
    memoryBytes: Number(read('/sys/fs/cgroup/memory/memory.limit_in_bytes')),
    cpuQuota: Number(read('/sys/fs/cgroup/cpu/cpu.cfs_quota_us')),
    cpuPeriod: Number(read('/sys/fs/cgroup/cpu/cpu.cfs_period_us')),
  };
`;

test.describe('code sandboxes', () => {
  test.skip(!process.env.E2E_CODE_SANDBOXES, 'needs a runner with code sandboxes enabled (e2e/run.sh or e2e/run-firecracker.sh)');
  test.describe.configure({ timeout: 180_000 });

  test.beforeAll(publishRuntimeVolume);

  test.afterEach(async () => {
    for (const id of created.splice(0)) await client.deleteCodeSandbox(id);
  });

  test('refuses a runtimeVersion without a runtime volume', async () => {
    const error = await client
      .createCodeSandbox({
        name: `e2e-${randomUUID()}`,
        runtime: 'n8n-js',
        runtimeVersion: '0.0.0-missing',
        maxConcurrency: 1,
        memoryMb: MEMORY_MB,
      })
      .catch((e: unknown) => e);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect(error).toMatchObject({ status: 422, reason: 'runtime_volume_not_found' });
  });

  test('runs a task and returns its result and console output', async () => {
    const id = await createCodeSandbox();

    const event = await runTask(id, 'console.log("hello", 1); return 40 + 2;');
    expect(event).toMatchObject({ type: 'done', result: { result: 42, console: ['hello 1'] } });
  });

  test('reports a task that throws as a user error', async () => {
    const id = await createCodeSandbox();

    const event = await runTask(id, 'console.log("before"); throw new Error("boom");');
    expect(event).toMatchObject({
      type: 'error',
      code: 'user_error',
      userError: { message: 'boom' },
      result: { console: ['before'] },
    });
  });

  // A Firecracker guest has no cgroups and does not enforce memoryMb.
  test('applies memoryMb and the runner CPU limit', DOCKER_ONLY, async () => {
    const id = await createCodeSandbox();

    const event = await runTask(id, READ_LIMITS);
    expect(event.type).toBe('done');
    const limits = (event as { result: { result: { memoryBytes: number; cpuQuota: number; cpuPeriod: number } } })
      .result.result;
    expect(limits.memoryBytes).toBe(MEMORY_MB * 1024 * 1024);
    expect(limits.cpuQuota / limits.cpuPeriod).toBeCloseTo(CPU_PERCENT / 100, 2);
  });

  test('cancels a running task and keeps the runtime', async () => {
    const id = await createCodeSandbox();
    const taskId = `t_${randomUUID().replace(/-/g, '')}`;
    const events = await client.runCodeTask(id, {
      spec: { taskId, timeoutMs: TASK_TIMEOUT_MS },
      taskInput: JSON.stringify({ code: 'for (;;) {}' }),
    });

    let terminal: CodeTaskEvent | undefined;
    for await (const event of events) {
      if (event.type === 'accepted') await client.cancelCodeTask(id, taskId);
      if (event.type === 'done' || event.type === 'error') {
        terminal = event;
        break;
      }
    }
    expect(terminal).toMatchObject({ type: 'error', taskId, code: 'cancelled' });

    // A DELETE on a finished task removes its outputs and succeeds.
    await client.cancelCodeTask(id, taskId);

    // A runtime the daemon had to stop fails all later tasks.
    expect(await runTask(id, 'return 1;')).toMatchObject({ type: 'done', result: { result: 1 } });
  });

  test('downloads and deletes the output files of a finished task', async () => {
    const id = await createCodeSandbox();

    const event = await runTask(id, 'return 42;');
    expect(event).toMatchObject({ type: 'done', outputs: [{ path: 'result.json' }] });
    const chunks: Buffer[] = [];
    for await (const chunk of await client.downloadCodeTaskOutput(id, event.taskId, 'result.json')) {
      chunks.push(Buffer.from(chunk));
    }
    expect(JSON.parse(Buffer.concat(chunks).toString('utf-8'))).toMatchObject({ result: 42 });

    await client.deleteCodeTaskOutputs(id, event.taskId);
    const error = await client.downloadCodeTaskOutput(id, event.taskId, 'result.json').catch((e: unknown) => e);
    expect(error).toBeInstanceOf(SandboxServiceError);
    expect((error as SandboxServiceError).status).toBe(404);
    // A second delete also succeeds.
    await client.deleteCodeTaskOutputs(id, event.taskId);
  });

  for (const memoryMb of [63, MAX_MEMORY_MB + 1]) {
    test(`refuses memoryMb ${memoryMb}, outside the range`, async () => {
      const error = await createCodeSandbox(memoryMb).catch((e: unknown) => e);
      expect(error).toBeInstanceOf(SandboxServiceError);
      expect((error as SandboxServiceError).status).toBe(400);
    });
  }
});
