import { requestAll } from './routes.js';

export { requestAll as default };

// A few more than the limit, so every counter is full.
export const options = {
  scenarios: {
    fill: {
      executor: 'shared-iterations',
      vus: 10,
      iterations: Number(__ENV.LIMIT) + 10,
      maxDuration: '2m',
    },
  },
};
