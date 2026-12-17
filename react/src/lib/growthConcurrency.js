import { requireCompleteBusiness } from './managementReceipt.js';

export const validGrowthConcurrency = value => Number.isInteger(value) && value >= 1 && value <= 128;

export function readGrowthConcurrency(body) {
  if (!validGrowthConcurrency(body?.growth_concurrency)) throw new Error('unavailable');
  return body.growth_concurrency;
}

export function canSaveGrowthConcurrency({ ready, loading, saving, value, saved }) {
  return ready === true && !loading && !saving && validGrowthConcurrency(saved)
    && validGrowthConcurrency(value) && value !== saved;
}

export function confirmGrowthConcurrencySave(body) {
  requireCompleteBusiness(body);
  if (body?.ok !== true) throw new Error('unconfirmed');
}
