import { check } from 'k6';
import exec from 'k6/execution';
import http from 'k6/http';

const rate = 100;
const warmup = Number(__ENV.WARMUP_SECONDS) * rate;
const seconds = Number(__ENV.WARMUP_SECONDS) + Number(__ENV.MEASURE_SECONDS);
const throughLimiter = __ENV.ROUTE === 'through';
const url = throughLimiter ? 'http://nginx:8080/abcdefg' : 'http://whoami/abcdefg';

// Requests start at a steady rate, however long the replies take. The warm-up
// is part of the same scenario so its connections are kept.
export const options = {
  scenarios: {
    steady: {
      executor: 'constant-arrival-rate',
      rate,
      duration: `${seconds}s`,
      preAllocatedVUs: 20,
    },
  },
};

export default function () {
  const phase = exec.scenario.iterationInTest < warmup ? 'warmup' : 'measure';
  const res = http.get(url, { tags: { phase } });
  check(res, {
    'got 200': (r) => r.status === 200,
    // No header means Redis wasn't asked, which would look faster.
    'was rate limited only on the way through the limiter': (r) =>
      ('X-Ratelimit-Limit' in r.headers) === throughLimiter,
  });
}
