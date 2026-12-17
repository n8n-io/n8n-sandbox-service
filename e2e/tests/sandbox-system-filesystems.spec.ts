import { test, expect } from '@playwright/test';
import './matchers';
import { createSandbox, deleteSandbox, exec, execWithTransientRetry } from './helpers';
import { FIRECRACKER_ONLY } from './tags';

// Docker gives a container /proc, /sys, /dev/pts, /dev/shm and the /dev links
// into /proc. A Firecracker guest's daemon mounts them itself.
test.describe.configure({ mode: 'serial' });

test.describe('sandbox system filesystems', () => {
  let sandboxId: string;

  test.beforeAll(async () => {
    sandboxId = await createSandbox();
    await execWithTransientRetry(sandboxId, 'true', { timeoutMs: 5_000, retryWindowMs: 12_000 });
  });

  test.afterAll(async () => {
    await deleteSandbox(sandboxId);
  });

  test('Python multiprocessing and pty work', async () => {
    const pool = await exec(
      sandboxId,
      'python3 -c "import multiprocessing as mp; pool = mp.Pool(2); ' +
        'print(sum(pool.map(abs, [-1, -2]))); pool.close(); pool.join()"',
    );
    expect(pool).toHaveSucceeded();
    expect(pool.stdout.trim()).toBe('3');

    const pty = await exec(
      sandboxId,
      'python3 -c "import os, pty; _, follower = pty.openpty(); print(os.ttyname(follower))"',
    );
    expect(pty).toHaveSucceeded();
    expect(pty.stdout.trim()).toMatch(/^\/dev\/pts\/\d+$/);
  });

  test('Node reads its memory, CPUs and executable', async () => {
    const result = await exec(
      sandboxId,
      `node -e "const os = require('os'), path = require('path'); ` +
        `console.log(process.memoryUsage().rss > 0, os.cpus().length > 0, path.isAbsolute(process.execPath))"`,
    );
    expect(result).toHaveSucceeded();
    expect(result.stdout.trim()).toBe('true true true');
  });

  test('bash process substitution and the standard stream links work', async () => {
    const result = await exec(
      sandboxId,
      `bash -c 'cat <(echo substituted)' && echo piped | cat /dev/stdin && ` +
        'echo out > /dev/stdout && echo err > /dev/stderr',
    );
    expect(result).toHaveSucceeded();
    expect(result.stdout).toBe('substituted\npiped\nout\n');
    expect(result.stderr).toBe('err\n');
  });

  test('/dev/shm is writable and /sys is read-only', async () => {
    const shm = await exec(sandboxId, 'echo shared > /dev/shm/probe && cat /dev/shm/probe && rm /dev/shm/probe');
    expect(shm).toHaveSucceeded();
    expect(shm.stdout).toBe('shared\n');

    const sys = await exec(sandboxId, 'touch /sys/probe');
    expect(sys.exitCode, 'expected a write to /sys to be refused').not.toBe(0);
    expect(sys.stderr).toMatch(/Read-only file system/);
  });

  test('are mounted with the options Docker uses', FIRECRACKER_ONLY, async () => {
    const result = await exec(
      sandboxId,
      `awk '$2 ~ /^\\/(proc|sys|dev\\/pts|dev\\/shm)$/ { print $2, $3, $4 }' /proc/self/mounts`,
    );
    expect(result).toHaveSucceeded();
    expect(result.stdout.trim().split('\n')).toEqual([
      '/proc proc rw,nosuid,nodev,noexec,relatime',
      '/sys sysfs ro,nosuid,nodev,noexec,relatime',
      '/dev/pts devpts rw,nosuid,noexec,relatime,gid=5,mode=620,ptmxmode=666',
      '/dev/shm tmpfs rw,nosuid,nodev,noexec,relatime,size=65536k',
    ]);
  });

  // Dropping root made the daemon non-dumpable, so the sandbox user cannot
  // read its environment, memory or file descriptors although both are uid 1000.
  test("the daemon's process is closed to the sandbox user", FIRECRACKER_ONLY, async () => {
    const status = await exec(
      sandboxId,
      `awk '$1 == "Name:" { print $2 } $1 == "Uid:" { print $2, $3, $4, $5 }' /proc/$PPID/status`,
    );
    expect(status).toHaveSucceeded();
    expect(status.stdout.trim().split('\n')).toEqual(['sandbox-daemon', '1000 1000 1000 1000']);

    for (const path of ['/proc/$PPID/environ', '/proc/$PPID/mem', '/proc/$PPID/fd/0']) {
      const read = await exec(sandboxId, `head -c 1 ${path}`);
      expect(read.exitCode, `expected a read of ${path} to be refused`).not.toBe(0);
      expect(read.stderr).toMatch(/Permission denied/);
    }
  });

  // The guest kernel's perf_event_paranoid=2 hides the addresses.
  test('/proc/kallsyms shows no kernel address', FIRECRACKER_ONLY, async () => {
    const result = await exec(
      sandboxId,
      `wc -l < /proc/kallsyms; awk '$1 !~ /^0+$/' /proc/kallsyms | wc -l`,
    );
    expect(result).toHaveSucceeded();
    const [symbols, withAddress] = result.stdout.trim().split('\n').map(Number);
    expect(symbols, 'expected /proc/kallsyms to list symbols').toBeGreaterThan(0);
    expect(withAddress).toBe(0);
  });
});
