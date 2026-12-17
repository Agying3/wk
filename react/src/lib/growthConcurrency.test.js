import test from 'node:test';
import assert from 'node:assert/strict';
import { canSaveGrowthConcurrency, confirmGrowthConcurrencySave, readGrowthConcurrency } from './growthConcurrency.js';
import { MANAGEMENT_RECEIPT, businessReceipt } from './managementReceipt.js';

test('growth writes require a readable current snapshot and a changed valid value', () => {
  const state = { ready: true, loading: false, saving: false, saved: 16, value: 24 };
  assert.equal(canSaveGrowthConcurrency(state), true);
  for (const blocked of [{ ready: false }, { saved: null }, { loading: true }, { saving: true }, { value: 16 }, { value: 0 }]) {
    assert.equal(canSaveGrowthConcurrency({ ...state, ...blocked }), false);
  }
  assert.equal(readGrowthConcurrency({ growth_concurrency: 32 }), 32);
  for (const body of [{}, { growth_concurrency: null }, { growth_concurrency: 0 }, { growth_concurrency: 129 }]) {
    assert.throws(() => readGrowthConcurrency(body));
  }
});

test('growth save confirmation retains legacy success but rejects unknown and partial receipts', () => {
  confirmGrowthConcurrencySave({ ok: true });
  assert.throws(() => confirmGrowthConcurrencySave({ ok: false }));
  for (const state of ['unknown', 'not_started']) {
    assert.throws(() => confirmGrowthConcurrencySave({ ok: true, [MANAGEMENT_RECEIPT]: {
      management: { applicability: 'confirmed', state }, business: businessReceipt({ ok: true }),
    } }));
  }
  assert.throws(() => confirmGrowthConcurrencySave({ ok: true, [MANAGEMENT_RECEIPT]: {
    management: { applicability: 'confirmed', state: 'committed' }, business: businessReceipt({ stop: true }),
  } }));
});
