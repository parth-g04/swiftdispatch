// k6 load test for the customer API (Phase 8).
//   k6 run -e API=http://localhost:8080 infra/k6/orders.js
import http from 'k6/http';
import { check, sleep } from 'k6';

const API = __ENV.API || 'http://localhost:8080';
const VEHICLES = ['2W', '3W', 'TRUCK_S', 'TRUCK_L'];

export const options = {
  scenarios: {
    customers: {
      executor: 'ramping-arrival-rate',
      startRate: 5,
      timeUnit: '1s',
      preAllocatedVUs: 50,
      maxVUs: 300,
      stages: [
        { target: 50, duration: '1m' },
        { target: 150, duration: '2m' },
        { target: 0, duration: '30s' },
      ],
    },
  },
  thresholds: {
    'http_req_duration{name:quote}': ['p(99)<300'],
    'http_req_duration{name:order}': ['p(99)<200'],
    http_req_failed: ['rate<0.01'],
  },
};

function rnd(a, b) {
  return a + Math.random() * (b - a);
}

export default function () {
  const pickup = { lat: rnd(21.10, 21.20), lng: rnd(79.00, 79.15) };
  const dropoff = { lat: rnd(21.08, 21.22), lng: rnd(78.98, 79.17) };
  const vehicle_type = VEHICLES[Math.floor(Math.random() * VEHICLES.length)];
  const headers = { 'Content-Type': 'application/json' };

  const q = http.post(`${API}/v1/quotes`, JSON.stringify({ pickup, dropoff, vehicle_type }), { headers, tags: { name: 'quote' } });
  if (!check(q, { 'quote 200': (r) => r.status === 200 })) return;
  const o = http.post(`${API}/v1/orders`, JSON.stringify({ quote_id: q.json('quote_id'), customer_id: __VU }), { headers, tags: { name: 'order' } });
  check(o, { 'order 201': (r) => r.status === 201 });
  if (Math.random() < 0.05 && o.status === 201) {
    http.post(`${API}/v1/orders/${o.json('id')}/cancel`, null, { tags: { name: 'cancel' } });
  }
  sleep(0.1);
}
