import http from 'k6/http';
import { check } from 'k6';

export const options = {
    vus: 50,
    duration: '30s',
};

export default function () {
    const res = http.get('http://localhost:8080/api/v1/users', {
        headers: { 'X-User-ID': `user-${Math.floor(Math.random() * 20)}` },
    });

    check(res, {
        'status is 200 or 429': (r) => r.status === 200 || r.status === 429,
    });
}