// Look at a sandbox's Firecracker process from the runner host.
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

export type CommandResult = { status: number | null; output: string };

export function run(command: string, args: string[]): CommandResult {
  const result = spawnSync(command, args, { encoding: 'utf8' });
  return { status: result.status, output: `${result.stdout}${result.stderr}`.trim() };
}

// The runner names a microVM after the first 12 hex digits of the sandbox id's
// SHA-256, and jailer passes that name to Firecracker as its --id.
export function vmID(sandboxId: string): string {
  return `sandbox-${createHash('sha256').update(sandboxId).digest('hex').slice(0, 12)}`;
}

export function firecrackerPid(sandboxId: string): string {
  const processes = run('pgrep', ['-x', 'firecracker', '-a']).output.split('\n');
  const match = processes.find((line) => line.includes(vmID(sandboxId)));
  if (!match) {
    throw new Error(`no firecracker process for ${vmID(sandboxId)} among:\n${processes.join('\n')}`);
  }
  return match.split(' ')[0];
}

// The uid jailer gave a Firecracker process. Its gid is the same number.
export function jailerID(pid: string): string {
  const uid = /^Uid:\s+(\d+)/m.exec(readFileSync(`/proc/${pid}/status`, 'utf8'));
  if (!uid) {
    throw new Error(`no uid for process ${pid}`);
  }
  return uid[1];
}

export function shellAs(id: string, script: string): CommandResult {
  return run('sudo', ['setpriv', `--reuid=${id}`, `--regid=${id}`, '--clear-groups', 'sh', '-c', script]);
}
