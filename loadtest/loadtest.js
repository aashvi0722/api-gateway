// Checks behaviour under load: k6 run loadtest/loadtest.js
// k6 is a single client, so most responses should be 429 with default limits.
import http from 'k6/http';
import { check } from 'k6';

const baseURL = __ENV.BASE_URL || 'http://localhost:8080';

export const options = {
  vus: 50,
  duration: '30s',
  thresholds: {
    checks: ['rate>0.999'],
    http_req_duration: ['p(95)<50'],
  },
};

export default function () {
  const res = http.get(`${baseURL}/api/v1/users/7`);
  check(res, {
    'allowed or rate limited': (r) => r.status === 200 || r.status === 429,
    'rate limited responses say when to retry': (r) =>
      r.status !== 429 || r.headers['Retry-After'] !== undefined,
  });
}
