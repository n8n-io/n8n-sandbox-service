import { readFileSync } from 'node:fs';
import { expect, test } from '@playwright/test';
import { run, shellAs } from './firecracker-helpers';
import { createSandbox, deleteSandbox, exec } from './helpers';
import { FIRECRACKER_ONLY } from './tags';

// nobody, a user other than the runner's.
const OTHER_USER = '65534';

// The proxy address of a sandbox, as the runner logs it on create.
function daemonURL(log: string, sandboxId: string): string {
  const line = readFileSync(log, 'utf8')
    .split('\n')
    .find((entry) => entry.includes('"firecracker sandbox created"') && entry.includes(sandboxId));
  if (!line) {
    throw new Error(`no create of ${sandboxId} in ${log}`);
  }
  return JSON.parse(line).daemon_url;
}

test.describe('Firecracker sandbox proxy ports', FIRECRACKER_ONLY, () => {
  test.describe.configure({ timeout: 180_000 });

  test("only the runner's user connects to the proxy port of a sandbox", async () => {
    const log = process.env.E2E_RUNNER_LOG;
    test.skip(!log, 'needs E2E_RUNNER_LOG from e2e/run-firecracker.sh');
    const id = await createSandbox();
    try {
      const healthz = `curl -sS --max-time 5 ${daemonURL(log!, id)}/healthz`;
      // The runner runs as root. An answer for root shows that the port is
      // live, so the refusal below means something.
      const asRunner = run('sudo', ['sh', '-c', healthz]);
      expect(asRunner.status, asRunner.output).toBe(0);

      // curl exits with 7 when it cannot connect.
      const asOther = shellAs(OTHER_USER, healthz);
      expect(asOther.status, asOther.output).toBe(7);

      const result = await exec(id, 'echo ok');
      expect(result.stdout.trim()).toBe('ok');
    } finally {
      await deleteSandbox(id);
    }
  });
});
