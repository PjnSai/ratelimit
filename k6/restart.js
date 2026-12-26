import http from 'k6/http';

const url = 'http://nginx:8080';

function steady(exec, rate) {
  return {
    executor: 'constant-arrival-rate',
    exec,
    rate,
    duration: `${__ENV.SECONDS}s`,
    // Enough for a stopped limiter to hold some of them up.
    preAllocatedVUs: 50,
  };
}

export const options = {
  scenarios: {
    get: steady('get', 50),
    head: steady('head', 10),
    post: steady('post', 5),
  },
};

export function get() {
  http.get(`${url}/abcdefg`);
}

export function head() {
  http.head(`${url}/abcdefg`);
}

export function post() {
  http.post(`${url}/api/v1/links`, '{}');
}
