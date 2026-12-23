import { expect, test } from '@playwright/test';
import { firecrackerPid, jailerID, shellAs } from './firecracker-helpers';
import { createSandbox, deleteSandbox } from './helpers';
import { FIRECRACKER_ONLY } from './tags';

// The default data dir of e2e/run-firecracker.sh.
const DATA_DIR = '/var/sandboxes';

test.describe('Firecracker microVMs run as their own users', FIRECRACKER_ONLY, () => {
  test.describe.configure({ timeout: 180_000 });

  test("one sandbox's user cannot read or write another's rootfs and memory", async () => {
    const first = await createSandbox();
    let second = '';
    try {
      second = await createSandbox();
      const pid = firecrackerPid(first);
      const owner = jailerID(pid);
      const other = jailerID(firecrackerPid(second));
      expect(other).not.toBe(owner);

      for (const file of ['rootfs.ext4', 'snapshot_mem']) {
        const jailed = `/proc/${pid}/root/${file}`;
        // Its own user reads it, so the refusals below mean something.
        expect(shellAs(owner, `head -c 1 ${jailed} | wc -c`).output).toBe('1');
        for (const path of [jailed, `${DATA_DIR}/${first}/${file}`]) {
          for (const script of [`head -c 1 ${path}`, `: >> ${path}`]) {
            const refused = shellAs(other, script);
            expect(refused.status, script).not.toBe(0);
            expect(refused.output, script).toContain('Permission denied');
          }
        }
      }
    } finally {
      await deleteSandbox(first);
      if (second) {
        await deleteSandbox(second);
      }
    }
  });
});
