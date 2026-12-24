// Measures the speed of the gateway. Create a key with a high limit first:
//   docker compose run --rm keys create -name load -routes "*" -capacity 1000000 -refill 1000000
//   docker compose run --rm -e API_KEY=gw_... load
// Then repeat it with a different number of gateways and compare http_reqs.
import http from 'k6/http';
import { check } from 'k6';

const baseURL = __ENV.BASE_URL || 'http://localhost:8080';
const params = { headers: { Authorization: `Bearer ${__ENV.API_KEY}` } };

export const options = {
  vus: 100,
  duration: '20s',
  thresholds: { checks: ['rate>0.999'] },
};

export default function () {
  const res = http.get(`${baseURL}/api/v1/users/7`, params);
  check(res, { 'status is 200': (r) => r.status === 200 });
}
