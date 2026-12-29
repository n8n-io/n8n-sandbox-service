import { test, expect } from '@playwright/test';
import './matchers';
import { adminClient, execWithTransientRetry } from './helpers';
import {
  activeOn,
  burst,
  createdIds,
  deleteAll,
  placements,
  placementsSince,
  settle,
  statuses,
} from './capacity-helpers';
import { FIRECRACKER_ONLY } from './tags';

// Run from e2e/run-firecracker-two-runners.sh. Firecracker only, because a
// Docker runner never refuses a create.
test.describe('Placement retry across runners', FIRECRACKER_ONLY, () => {
  const addrs = [process.env.E2E_RUNNER1_HTTP_ADDR ?? '', process.env.E2E_RUNNER2_HTTP_ADDR ?? ''];
  const capacities = [
    Number(process.env.E2E_RUNNER1_CAPACITY_TOTAL ?? 0),
    Number(process.env.E2E_RUNNER2_CAPACITY_TOTAL ?? 0),
  ];

  test('a create refused by a full runner is placed on the other one', async () => {
    test.skip(
      addrs.some((a) => !a) || capacities.some((c) => !c),
      'needs the two-runner harness (e2e/run-firecracker-two-runners-azure.sh)',
    );
    test.setTimeout(600_000);

    let retried = false;
    // Six rounds all miss the refusal in about 0.04% of runs.
    for (let round = 1; round <= 6 && !retried; round++) {
      expect(await settle(addrs), 'runners should start empty').toEqual([0, 0]);

      // The burst fills both runners. Picks are random, so unless they split it
      // exactly by capacity (27% of bursts with 4 + 4 slots), one runner gets
      // more creates than it has slots. It refuses the rest, which the API
      // places on the other runner.
      const n = capacities[0] + capacities[1];
      const before = await placements();
      const answers = await burst(n);
      const ids = createdIds(answers);
      try {
        expect(statuses(answers)).toEqual(Array(n).fill(201));
        // Both runners end full, with nothing left behind by the refusals.
        expect(addrs.map(activeOn)).toEqual(capacities);

        const delta = await placementsSince(before);
        expect(delta.first_choice + delta.retried).toBe(n);
        retried = delta.retried > 0;
        if (!retried) {
          continue;
        }
        const admin = adminClient();
        for (const id of ids) {
          expect(await execWithTransientRetry(id, 'echo placed', undefined, admin)).toHaveSucceeded();
        }
      } finally {
        await deleteAll(ids);
      }
    }
    expect(retried, 'every burst was placed without a refusal').toBe(true);
  });
});
