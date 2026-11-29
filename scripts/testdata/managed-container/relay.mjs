// Deterministic conformance fixture only. Both TCP endpoints stay on loopback;
// one private provider-state Unix socket connects the owned namespaces.
import http from 'node:http';
import { writeFileSync } from 'node:fs';
const server = http.createServer({maxHeaderSize: 65536}, (request, response) => {
  let size = 0;
  const upstream = http.request({socketPath: '/state/fixture-gateway.sock', path: request.url,
    method: request.method, headers: request.headers, timeout: 300000}, incoming => {
    response.writeHead(incoming.statusCode, incoming.headers);
    incoming.on('error', () => response.destroy());
    incoming.on('aborted', () => response.destroy());
    incoming.pipe(response);
  });
  request.on('data', chunk => { size += chunk.length; if (size > 4 * 1024 * 1024) upstream.destroy(); });
  request.on('aborted', () => upstream.destroy());
  upstream.on('timeout', () => upstream.destroy());
  upstream.on('error', () => response.destroy());
  response.on('close', () => upstream.destroy());
  request.pipe(upstream);
});
server.requestTimeout = 300000;
server.headersTimeout = 5000;
server.listen(44135, '127.0.0.1', () => writeFileSync('/tmp/managed-fixture-relay-ready', 'ready'));
