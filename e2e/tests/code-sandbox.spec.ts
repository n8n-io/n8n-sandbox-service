import { createHash, randomUUID } from 'node:crypto';
import { createReadStream } from 'node:fs';
import { test, expect } from '@playwright/test';
import { SandboxServiceError, type CodeSandbox, type CodeTaskEvent } from '@n8n/sandbox-client';
import { adminClient, createSandbox, deleteSandbox, execWithTransientRetry } from './helpers';
import { DOCKER_ONLY } from './tags';

// Runs against the code base image and the e2e-only runtime volume
// (e2e/code-runtime). Its runtime runs the `code` of task.json as an async
// function body with `require` and `console`, and puts {result, console} in
// result.json. e2e/run.sh builds the volume, enables code sandboxes on the
// runner and sets the limits checked here.

// Without the variables, the API and runner defaults apply.
const CPU_PERCENT = Number(process.env.E2E_CODE_CPU_PERCENT || '100');
const MAX_MEMORY_MB = Number(process.env.E2E_CODE_MAX_MEMORY_MB || '1024');
const MEMORY_MB = 384;
const RUNTIME_VERSION = '0.0.0-e2e';

const TASK_TIMEOUT_MS = 30_000;

// A task that still runs when its sandbox starts to drain.
const SLOW_TASK_MS = 5_000;
const SLOW_TASK = `await new Promise((resolve) => setTimeout(resolve, ${SLOW_TASK_MS})); return 42;`;

// Longer than SLOW_TASK_MS, so the task ends in the grace period.
const GRACE_PERIOD_SECONDS = 60;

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
    throw new Error('E2E_CODE_RUNTIME_TAR is not set (e2e/run.sh sets it)');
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

// Creates the code sandbox of a name in a group.
async function createGroupedCodeSandbox(name: string, group: string): Promise<CodeSandbox> {
  const sandbox = await client.createCodeSandbox({
    name,
    group,
    runtime: 'n8n-js',
    runtimeVersion: RUNTIME_VERSION,
    maxConcurrency: 1,
    memoryMb: MEMORY_MB,
  });
  expect(sandbox.created).toBe(true);
  created.push(sandbox.id);
  return sandbox;
}

type StartedTask = { taskId: string; events: AsyncGenerator<CodeTaskEvent, void, undefined> };

// Resolves when the daemon has accepted the task.
async function startTask(sandboxId: string, code: string): Promise<StartedTask> {
  const taskId = `t_${randomUUID().replace(/-/g, '')}`;
  const events = await client.runCodeTask(sandboxId, {
    spec: { taskId, timeoutMs: TASK_TIMEOUT_MS },
    taskInput: JSON.stringify({ code }),
  });
  return { taskId, events };
}

// Returns the status of the answer to a new task. Fails if the sandbox takes
// the task.
async function refusedTaskStatus(sandboxId: string): Promise<number> {
  const error = await startTask(sandboxId, 'return 1;').catch((e: unknown) => e);
  expect(error).toBeInstanceOf(SandboxServiceError);
  return (error as SandboxServiceError).status;
}

async function terminalEvent({ taskId, events }: StartedTask): Promise<CodeTaskEvent> {
  for await (const event of events) {
    if (event.type === 'done' || event.type === 'error') {
      expect(event.taskId).toBe(taskId);
      return event;
    }
  }
  throw new Error('task stream ended without a terminal event');
}

async function runTask(sandboxId: string, code: string): Promise<CodeTaskEvent> {
  return terminalEvent(await startTask(sandboxId, code));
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

test.describe('code sandboxes', DOCKER_ONLY, () => {
  test.skip(!process.env.E2E_CODE_SANDBOXES, 'needs a runner with code sandboxes enabled (e2e/run.sh)');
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

  test('blocks outbound TCP from user code', async () => {
    // Use a literal IP so a DNS failure cannot hide an open route.
    const host = '1.1.1.1';
    const port = 80;
    const codeSandboxId = await createCodeSandbox();
    const regularSandboxId = await createSandbox({ egress: 'public' });
    try {
      const control = await execWithTransientRetry(regularSandboxId, `timeout 3 bash -c 'exec 3<>/dev/tcp/${host}/${port}'`);
      expect(control.exitCode, 'public sandbox must reach the target').toBe(0);

      const event = await runTask(codeSandboxId, `
        const net = require('node:net');
        return await new Promise((resolve) => {
          const socket = net.createConnection({ host: '${host}', port: ${port} });
          const finish = (result) => { socket.destroy(); resolve(result); };
          socket.once('connect', () => finish('connected'));
          socket.once('error', (error) => finish(error.code));
          socket.setTimeout(3000, () => finish('ETIMEDOUT'));
        });
      `);
      expect(event).toMatchObject({
        type: 'done',
        result: { result: expect.stringMatching(/^(ENETUNREACH|EHOSTUNREACH|ETIMEDOUT)$/) },
      });
    } finally {
      await deleteSandbox(regularSandboxId);
    }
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

  test('applies memoryMb and the runner CPU limit', async () => {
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

  test('a grace period lets a running task finish and gives the name a new sandbox', async () => {
    const name = `e2e-${randomUUID()}`;
    const group = `e2e-${randomUUID()}`;
    const draining = await createGroupedCodeSandbox(name, group);
    const task = await startTask(draining.id, SLOW_TASK);
    // Exclude the runtime's cold start from the delete time.
    const startedAt = Date.now();

    await client.deleteCodeSandboxGroup(group, { gracePeriodSeconds: GRACE_PERIOD_SECONDS });
    expect(Date.now() - startedAt).toBeLessThan(SLOW_TASK_MS);

    const current = await createGroupedCodeSandbox(name, group);
    expect(current.id).not.toBe(draining.id);
    expect(await terminalEvent(task)).toMatchObject({ type: 'done', result: { result: 42 } });
  });

  test('a draining sandbox takes no new task and is deleted after its task', async () => {
    const group = `e2e-${randomUUID()}`;
    const { id } = await createGroupedCodeSandbox(`e2e-${randomUUID()}`, group);
    const task = await startTask(id, SLOW_TASK);

    await client.deleteCodeSandboxGroup(group, { gracePeriodSeconds: GRACE_PERIOD_SECONDS });
    expect(await refusedTaskStatus(id)).toBe(410);

    const event = await terminalEvent(task);
    expect(event.type).toBe('done');
    // The daemon has drained only when it keeps no output file.
    await client.deleteCodeTaskOutputs(id, event.taskId);
    // The API answers 404 for a sandbox that it no longer has.
    await expect.poll(() => refusedTaskStatus(id), { timeout: 20_000 }).toBe(404);
  });

  test('a group delete with no grace period deletes the sandbox at once', async () => {
    const group = `e2e-${randomUUID()}`;
    const { id } = await createGroupedCodeSandbox(`e2e-${randomUUID()}`, group);

    await client.deleteCodeSandboxGroup(group);

    expect(await refusedTaskStatus(id)).toBe(404);
  });
});
