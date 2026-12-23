import { test, expect } from '@playwright/test';
import { firecrackerPid, jailerID, run, shellAs } from './firecracker-helpers';
import { createSandbox, deleteSandbox } from './helpers';
import { FIRECRACKER_ONLY } from './tags';

const TEMPLATE_KERNEL = '/srv/firecracker/template/vmlinux';

// Every jail on a host binds the same kernel file, so a Firecracker process that
// could write it would choose the kernel later sandboxes boot.
test.describe('Firecracker guest kernel is read-only', FIRECRACKER_ONLY, () => {
  // The runner checks the same on every start, so a runner that is ready after
  // a restart has passed it again.
  test('template kernel is root-owned and not writable', () => {
    const stat = run('stat', ['-c', '%u:%g %a', TEMPLATE_KERNEL]);
    expect(stat.output).toBe('0:0 444');
  });

  test('a jailed Firecracker cannot open the kernel for writing', async () => {
    const id = await createSandbox();
    try {
      // The kernel as the jailed process sees it, in its own mount namespace.
      const pid = firecrackerPid(id);
      const kernel = `/proc/${pid}/root/vmlinux`;

      // Reading has to work for the same user on the same path, or the refused
      // write below would prove nothing.
      const magic = shellAs(jailerID(pid), `head -c 4 ${kernel} | od -An -tx1`);
      expect(magic.output.replace(/\s+/g, '')).toBe('7f454c46');

      const write = shellAs(jailerID(pid), `: >> ${kernel}`);
      expect(write.status, write.output).not.toBe(0);

      // File permissions do not stop root, so this refusal is the read-only mount.
      const rootWrite = run('sudo', ['sh', '-c', `: >> ${kernel}`]);
      expect(rootWrite.status, rootWrite.output).not.toBe(0);
      expect(rootWrite.output).toContain('Read-only file system');
    } finally {
      await deleteSandbox(id);
    }
  });
});
