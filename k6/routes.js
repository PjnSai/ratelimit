import { check } from 'k6';
import http from 'k6/http';

// One route per algorithm, matching rules.yaml.
const routes = {
  fixed_window: '/',
  sliding_log: '/api/v1/manage/k6',
  token_bucket: '/abcdefg',
};

// Sends the same request to all three routes at once.
export function requestAll() {
  const requests = Object.entries(routes).map(([algorithm, path]) => [
    'GET',
    `http://nginx:8080${path}`,
    null,
    { tags: { algorithm } },
  ]);
  for (const res of http.batch(requests)) {
    check(res, {
      'was rate limited': (r) => r.headers['X-Ratelimit-Limit'] === __ENV.LIMIT,
    });
  }
}
