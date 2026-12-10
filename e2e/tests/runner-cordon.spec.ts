import { test, expect } from '@playwright/test';
import { ADMIN_API_KEY, createSandbox, deleteSandbox, execWithTransientRetry, scrapeRunnerMetrics } from './helpers';
import { placements, placementsSince, postCreate } from './capacity-helpers';
import { cordonRequest, liveRunners, setCordon, waitForAdminCordoned } from './cordon-helpers';
import { parseGauge } from './metrics-helpers';

// Run from e2e/run.sh or e2e/run-firecracker.sh: every runner is cordoned, so
// every create must fail until they are uncordoned. A stopped sandbox on a
// cordoned runner is covered in sandbox-idle-ttl.spec.ts, where the API stops it.
test.describe('Runner cordon', () => {
  test.beforeEach(() => {
    test.skip(!process.env.E2E_RUNNER_CONTROL_GRPC_ADDR, 'needs the single-runner lane, whose runner metrics the test scrapes');
  });

  test('a cordoned runner takes no new creates and keeps serving its running sandboxes', async () => {
    const ids = (await liveRunners()).map((runner) => runner.id);
    expect(ids.length).toBeGreaterThan(0);
    const id = await createSandbox();
    const leaked: string[] = [];
    try {
      for (const runner of ids) expect(await setCordon(runner, true)).toBe(true);
      expect(parseGauge(scrapeRunnerMetrics(), 'sandbox_runner_cordoned')).toBe(1);
      // Well inside the 10s heartbeat interval: the change is sent at once.
      await waitForAdminCordoned(true, 5_000);

      const before = await placements();
      const refused = await postCreate();
      if (refused.body.id) leaked.push(refused.body.id);
      expect(refused.status).toBe(503);
      expect(refused.body.reason).toBe('no_capacity');
      // Placement skipped the runner instead of asking it and being refused.
      expect(await placementsSince(before)).toMatchObject({ no_runner: 1, exhausted: 0 });

      const served = await execWithTransientRetry(id, "printf '%s' still-served");
      expect(served.stdout.trim()).toBe('still-served');

      for (const runner of ids) expect(await setCordon(runner, false)).toBe(false);
      expect(parseGauge(scrapeRunnerMetrics(), 'sandbox_runner_cordoned')).toBe(0);
      await waitForAdminCordoned(false, 5_000);
      leaked.push(await createSandbox());
    } finally {
      for (const runner of ids) await setCordon(runner, false).catch(() => {});
      await deleteSandbox(id);
      for (const extra of leaked) await deleteSandbox(extra);
    }
  });

  test('a cordon records its owner, and a scaler key changes only its own', async () => {
    const ids = (await liveRunners()).map((runner) => runner.id);
    expect(ids.length).toBeGreaterThan(0);
    try {
      for (const runner of ids) expect(await setCordon(runner, true)).toBe(true);
      await waitForAdminCordoned(true, 5_000);
      for (const runner of await liveRunners()) {
        expect(runner.cordoned_by).toBe('scaler');
        expect(Math.abs(Date.now() / 1000 - runner.cordoned_at)).toBeLessThan(60);
      }

      for (const runner of ids) expect(await setCordon(runner, false)).toBe(false);
      await waitForAdminCordoned(false, 5_000);
      for (const runner of ids) expect(await setCordon(runner, true)).toBe(true);
      await waitForAdminCordoned(true, 5_000);

      for (const runner of ids) expect(await setCordon(runner, true, ADMIN_API_KEY)).toBe(true);
      for (const runner of await liveRunners()) expect(runner.cordoned_by).toBe('admin');
      for (const runner of ids) {
        for (const cordoned of [true, false]) {
          const refused = await cordonRequest(runner, cordoned);
          expect(refused.status, JSON.stringify(refused.body)).toBe(409);
          expect(refused.body.error).toBe('runner cordoned by someone else');
        }
      }

      for (const runner of ids) expect(await setCordon(runner, false, ADMIN_API_KEY)).toBe(false);
      await waitForAdminCordoned(false, 5_000);
      for (const runner of await liveRunners()) {
        expect(runner.cordoned_by).toBe('');
        expect(runner.cordoned_at).toBe(0);
      }
    } finally {
      for (const runner of ids) await setCordon(runner, false, ADMIN_API_KEY).catch(() => {});
    }
  });
});
