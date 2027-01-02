import test from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { createWebFetchAdapter } from '../adapter/webfetch.mjs';

const CAP = 512 * 1024;

test('web_fetch reports whether a response exceeded its body byte cap', async (t) => {
  const previous = process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH;
  process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH = '1';
  t.after(() => {
    if (previous === undefined) delete process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH;
    else process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH = previous;
  });
  const server = createServer((req, res) => {
    if (req.url === '/chunked') {
      res.writeHead(200, { 'content-type': 'text/plain' });
      res.write(Buffer.alloc(CAP, 'x'));
      setImmediate(() => res.end('y'));
      return;
    }
    const bytes = Number(req.url.slice(1));
    res.writeHead(200, { 'content-type': 'text/plain', 'content-length': bytes });
    res.end(Buffer.alloc(bytes, 'x'));
  });
  server.listen(0, '127.0.0.1');
  t.after(() => {
    server.closeAllConnections();
    return new Promise((resolve) => server.close(resolve));
  });
  await once(server, 'listening');
  const base = `http://127.0.0.1:${server.address().port}`;
  const adapter = createWebFetchAdapter({});
  for (const bytes of [CAP - 1, CAP, CAP + 1]) {
    const result = await adapter.fetch({}, { url: `${base}/${bytes}` });
    assert.equal(result.base_resp.status_code, 0);
    assert.equal(result.bytes, Math.min(bytes, CAP));
    assert.equal(result.content.length, Math.min(bytes, CAP));
    assert.equal(result.truncated, bytes > CAP, `body of ${bytes} bytes`);
  }
  const chunked = await adapter.fetch({}, { url: `${base}/chunked` });
  assert.equal(chunked.base_resp.status_code, 0);
  assert.equal(chunked.bytes, CAP);
  assert.equal(chunked.content.length, CAP);
  assert.equal(chunked.truncated, true);
});
