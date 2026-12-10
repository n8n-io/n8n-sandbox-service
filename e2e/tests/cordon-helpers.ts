import { expect } from '@playwright/test';
import { BASE_URL, SCALER_API_KEY } from './helpers';

type AdminRunner = { id: string; cordoned: boolean; cordoned_by: string; cordoned_at: number; last_seen: number };

/** Runners that heartbeated recently, as GET /admin/runners reports them. */
export async function liveRunners(): Promise<AdminRunner[]> {
  const res = await fetch(`${BASE_URL}/admin/runners`, { headers: { 'X-Api-Key': SCALER_API_KEY } });
  expect(res.status).toBe(200);
  const body = (await res.json()) as { runners: AdminRunner[] };
  const now = Date.now() / 1000;
  return body.runners.filter((runner) => now - runner.last_seen < 45);
}

/** Cordons or uncordons a runner through the API, with the scaler key unless another is given. */
export async function cordonRequest(
  id: string,
  cordoned: boolean,
  apiKey = SCALER_API_KEY,
): Promise<{ status: number; body: Record<string, unknown> }> {
  const res = await fetch(`${BASE_URL}/admin/runners/${encodeURIComponent(id)}/cordon`, {
    method: cordoned ? 'PUT' : 'DELETE',
    headers: { 'X-Api-Key': apiKey },
  });
  return { status: res.status, body: (await res.json()) as Record<string, unknown> };
}

/** Like cordonRequest, but expects it to succeed and returns the cordon state. */
export async function setCordon(id: string, cordoned: boolean, apiKey = SCALER_API_KEY): Promise<boolean> {
  const { status, body } = await cordonRequest(id, cordoned, apiKey);
  expect(status, JSON.stringify(body)).toBe(200);
  expect(body.id).toBe(id);
  return body.cordoned as boolean;
}

export async function waitForAdminCordoned(want: boolean, timeoutMs: number): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const runners = await liveRunners();
    if (runners.length > 0 && runners.every((runner) => runner.cordoned === want)) return;
    if (Date.now() > deadline) {
      throw new Error(`/admin/runners did not report cordoned=${want} within ${timeoutMs}ms: ${JSON.stringify(runners)}`);
    }
    await new Promise((resolve) => setTimeout(resolve, 200));
  }
}
