import { sleep } from 'k6';

import { requestAll } from './routes.js';

export { requestAll as default };

const period = Number(__ENV.PERIOD_SECONDS);
// How long before a window's edge the traffic starts. That's time for 20
// requests, twice the limit.
const lead = period / 30;

export const options = {
  setupTimeout: `${2 * period + 10}s`,
  scenarios: {
    burst: {
      executor: 'constant-arrival-rate',
      rate: 600,
      timeUnit: `${period}s`,
      duration: `${Math.round((period * 61000) / 60)}ms`,
      preAllocatedVUs: 30,
    },
  },
};

// Fixed windows start on whole multiples of the period, in Unix time.
export function setup() {
  const now = Date.now() / 1000;
  const edge = Math.ceil((now + lead + 1) / period) * period;
  sleep(edge - lead - now);
}
