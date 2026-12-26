import { requestTo } from './routes.js';

// Four times the limit, in a quick burst.
export const options = {
  scenarios: {
    burst: {
      executor: 'shared-iterations',
      vus: 4,
      iterations: 4 * Number(__ENV.LIMIT),
      maxDuration: '30s',
    },
  },
};

export default function () {
  requestTo(['sliding_log']);
}
