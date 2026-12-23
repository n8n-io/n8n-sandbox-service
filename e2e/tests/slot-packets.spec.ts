import { expect, test } from '@playwright/test';
import { randomInt } from 'node:crypto';
import { createSocket } from 'node:dgram';
import { join } from 'node:path';
import './matchers';
import { firecrackerPid, run } from './firecracker-helpers';
import { createSandbox, deleteSandbox, exec, execWithTransientRetry, siblingOf } from './helpers';
import { FIRECRACKER_ONLY } from './tags';

const PACKET_HELPER = join(__dirname, 'slot-packets.py');

// TEST-NET-1 is outside the slot's blocked ranges. Adding one /32 at a time
// keeps parallel spec processes from sharing a listener address.
function addLoopbackAddress(): string {
  for (let attempt = 0; attempt < 20; attempt++) {
    const address = `192.0.2.${randomInt(1, 255)}`;
    const added = run('sudo', ['ip', 'addr', 'add', `${address}/32`, 'dev', 'lo']);
    if (added.status === 0) return address;
    if (!added.output.includes('File exists')) {
      throw new Error(`could not add the listener address ${address}: ${added.output}`);
    }
  }
  throw new Error('could not allocate a listener address in 192.0.2.0/24');
}

function macOf(links: string, interfaceName: string): string {
  const line = links.split('\n').find((entry) => {
    const displayedName = entry.trim().split(/\s+/)[1] ?? '';
    return displayedName.split('@')[0].replace(/:$/, '') === interfaceName;
  });
  const mac = /link\/ether ([0-9a-f:]{17})/.exec(line ?? '')?.[1];
  if (!mac) throw new Error(`no MAC address for ${interfaceName} in:\n${links}`);
  return mac;
}

// Root on the e2e host writes to Firecracker's TAP descriptor. This checks
// delivery through the slot, not which packets uid 1000 inside the guest can send.
test.describe('Slot packet delivery', FIRECRACKER_ONLY, () => {
  test("only the guest's own traffic reaches the host listener", async () => {
    const id = await createSandbox();
    let listenerAddress = '';
    let listener: ReturnType<typeof createSocket> | undefined;
    try {
      listenerAddress = addLoopbackAddress();
      const messages: string[] = [];
      listener = createSocket('udp4');
      listener.on('message', (message) => messages.push(message.toString()));
      await new Promise<void>((resolve, reject) => {
        listener!.once('error', reject);
        listener!.bind(0, listenerAddress, resolve);
      });

      const address = await execWithTransientRetry(id, 'hostname -I', { timeoutMs: 5_000 });
      expect(address).toHaveSucceeded();
      const guestIP = address.stdout.trim().split(/\s+/)[0];
      expect(guestIP).toMatch(/^\d+\.\d+\.\d+\.\d+$/);

      const pid = firecrackerPid(id);
      const namespace = (args: string[]) => run('sudo', ['nsenter', `--net=/proc/${pid}/ns/net`, ...args]);
      const route = namespace(['ip', '-4', 'route', 'show', 'default']);
      expect(route.status, route.output).toBe(0);
      const hostIP = /via (\S+) dev fc-uplink/.exec(route.output)?.[1];
      expect(hostIP, `slot default route: ${route.output}`).toBeTruthy();
      const hostVeth = (run('ip', ['-o', 'addr', 'show', 'to', hostIP!]).output.split(/\s+/)[1] ?? '').split(
        '@',
      )[0];
      expect(hostVeth, `host interface for ${hostIP}`).toMatch(/^fc-veth-\d+$/);

      const links = namespace(['ip', '-o', 'link', 'show']);
      expect(links.status, links.output).toBe(0);
      const token = `${process.pid}-${Date.now()}`;
      const listenerPort = listener.address().port;
      const sent = run('sudo', [
        'python3',
        PACKET_HELPER,
        '--pid',
        pid,
        '--tap-mac',
        macOf(links.output, 'fc-tap-0'),
        '--host-veth',
        hostVeth,
        '--uplink-mac',
        macOf(links.output, 'fc-uplink'),
        '--guest-ip',
        guestIP,
        '--other-ip',
        siblingOf(guestIP),
        '--listener-ip',
        listenerAddress,
        '--listener-port',
        String(listenerPort),
        '--token',
        token,
      ]);
      expect(sent.status, sent.output).toBe(0);

      const control = `own-${token}`;
      await expect.poll(() => messages, { message: 'expected the guest source control to arrive' }).toContain(control);
      // The helper sends synchronously and the control is last. Give the local
      // UDP socket one turn to deliver anything queued ahead of that control.
      await new Promise((resolve) => setTimeout(resolve, 100));
      expect(messages).toEqual([control]);

      const daemon = await execWithTransientRetry(id, 'printf daemon-proxy-ok', { timeoutMs: 5_000 });
      expect(daemon, 'expected the runner daemon proxy to answer').toHaveSucceeded();
      expect(daemon.stdout.trim()).toBe('daemon-proxy-ok');
      const egress = await exec(
        id,
        `curl -fsSL -o /dev/null -w '%{http_code}' --max-time 15 https://example.com/`,
        { timeoutMs: 30_000 },
      );
      expect(egress, 'expected ordinary guest egress to keep working').toHaveSucceeded();
      expect(egress.stdout.trim()).toBe('200');
    } finally {
      if (listener) {
        await new Promise<void>((resolve) => listener!.close(resolve));
      }
      if (listenerAddress) {
        const removed = run('sudo', ['ip', 'addr', 'del', `${listenerAddress}/32`, 'dev', 'lo']);
        expect.soft(removed.status, `expected ${listenerAddress} to be removed: ${removed.output}`).toBe(0);
      }
      await deleteSandbox(id);
    }
  });
});
