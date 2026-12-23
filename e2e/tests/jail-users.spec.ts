import { readFileSync } from 'node:fs';
import { expect, test } from '@playwright/test';
import { firecrackerPid, jailerID, run, shellAs, vmID } from './firecracker-helpers';
import { createSandbox, deleteSandbox, execWithTransientRetry, stopSandboxViaRunner } from './helpers';
import './matchers';
import { FIRECRACKER_ONLY } from './tags';

// The defaults of e2e/run-firecracker.sh and of the runner.
const DATA_DIR = '/var/sandboxes';
const JAILS_DIR = '/srv/jailer/firecracker';
const SANDBOX_FILES = ['rootfs.ext4', 'snapshot_mem', 'snapshot_state'];

function ownerAndMode(path: string): string {
  return run('sudo', ['stat', '-L', '-c', '%u:%g %a', path]).output;
}

function expectRefused(id: string, script: string): void {
  const result = shellAs(id, script);
  expect(result.status, `${script} as ${id}`).not.toBe(0);
  expect(result.output, `${script} as ${id}`).toMatch(/Permission denied|not permitted/);
}

test.describe('Firecracker microVMs run as their own users', FIRECRACKER_ONLY, () => {
  test.describe.configure({ timeout: 180_000 });

  test('a running sandbox cannot reach another one', async () => {
    const first = await createSandbox();
    let second = '';
    try {
      second = await createSandbox();
      const pid = firecrackerPid(first);
      const owner = jailerID(pid);
      const other = jailerID(firecrackerPid(second));
      expect(other).not.toBe(owner);
      // No host account has an id above 65535.
      expect(Number(owner)).toBeGreaterThan(65535);
      expect(readFileSync(`/proc/${pid}/status`, 'utf8')).toMatch(/^Groups:\s*$/m);

      const netns = run('sudo', ['ip', 'netns', 'identify', pid]).output;
      expect(run('sudo', ['ip', 'netns', 'exec', netns, 'cat', '/sys/class/net/fc-tap-0/owner']).output).toBe(owner);

      for (const file of SANDBOX_FILES) {
        const paths = [`/proc/${pid}/root/${file}`, `${JAILS_DIR}/${vmID(first)}/root/${file}`, `${DATA_DIR}/${first}/${file}`];
        // Its own user reads it, so the refusals below mean something.
        expect(shellAs(owner, `head -c 1 ${paths[0]} | wc -c`).output).toBe('1');
        for (const path of paths) {
          expect(ownerAndMode(path), path).toBe(`${owner}:${owner} 600`);
          expectRefused(other, `head -c 1 ${path}`);
          expectRefused(other, `: >> ${path}`);
        }
      }
      // The kernel and the volume images bound in a jail are readable by all, so
      // the runner closes the jail directory to other users.
      expect(ownerAndMode(`${JAILS_DIR}/${vmID(first)}`)).toBe('0:0 700');
      expectRefused(other, `head -c 1 ${JAILS_DIR}/${vmID(first)}/root/vmlinux`);
      expect(shellAs(owner, `kill -0 ${pid}`).status).toBe(0);
      expectRefused(other, `kill -0 ${pid}`);
    } finally {
      await deleteSandbox(first);
      if (second) {
        await deleteSandbox(second);
      }
    }
  });

  test('a stop takes the files back, and a wake hands them to the user of its slot', async () => {
    const id = await createSandbox();
    try {
      stopSandboxViaRunner(id);
      for (const file of SANDBOX_FILES) {
        expect(ownerAndMode(`${DATA_DIR}/${id}/${file}`), file).toBe('0:0 600');
      }

      expect(await execWithTransientRetry(id, 'true')).toHaveSucceeded();
      const owner = jailerID(firecrackerPid(id));
      for (const file of SANDBOX_FILES) {
        expect(ownerAndMode(`${DATA_DIR}/${id}/${file}`), file).toBe(`${owner}:${owner} 600`);
      }
    } finally {
      await deleteSandbox(id);
    }
  });

  test('only root can write what sandboxes are cloned from', () => {
    for (const path of ['template/rootfs.ext4', 'snapshots/snapshot_mem', 'snapshots/snapshot_state']) {
      expect(ownerAndMode(`/srv/firecracker/${path}`), path).toBe('0:0 644');
    }
  });
});
