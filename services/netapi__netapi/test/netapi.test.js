import assert from 'node:assert/strict';
import test from 'node:test';

import { GrpcError } from '@chaitin-ai/octobus-sdk';

import { handlers, METHODS, _test } from '../src/netapi.js';
import { service } from '../src/service.js';

const originalFetch = globalThis.fetch;
const originalConsoleLog = console.log;
const originalConsoleError = console.error;

// Shapes follow the examples of https://netapi.com/help/api/
const COMPROMISED_DOMAIN = {
  value: 'phish.example',
  type: 'domain',
  listed_now: true,
  listed_ever: true,
  matched_value: 'phish.example',
  first_seen: '2025-10-28',
  last_seen: '2026-12-17 01:05:49 UTC',
  block_reason: 'hole.cert.pl',
  threat_type: 'cert-polska',
  registrar: { id: 2487, name: 'Internet Domain Service BS Corp', brand_name: 'Internet.bs', page: 'https://netapi.com/whois-internet-domain-service-bs-corp/' },
  note: 'In the current compromised domain list.',
  source: 'NetAPI compromised feed, updated daily (CC BY 4.0)',
};

const COMPROMISED_IP = {
  value: '198.51.100.7',
  type: 'ip',
  listed_now: true,
  listed_ever: true,
  matched_value: '198.51.100.7',
  first_seen: '2026-12-09',
  last_seen: '2026-12-17 09:35:08 UTC',
  block_reason: 'NetAPI network sensors: brute force',
  threat_type: null,
  registrar: null,
  note: 'Seen in the compromised feed within the last 48 hours.',
};

const RANK = {
  domain: 'github.com',
  in_top_1m: true,
  rank: 11,
  snapshot_date: '2026-12-17',
  tld: 'com',
  rank_in_tld: 10,
  tld_sites_in_top_1m: 421805,
};

const LOOKUP_DOMAIN = {
  domain: 'github.com',
  tld: 'com',
  found: true,
  dns: ['dns1.p08.nsone.net', 'dns2.p08.nsone.net'],
  dns_provider: { name: 'IBM NS1', page: 'https://netapi.com/dns-ibm-ns-1/', domains: 3556040 },
  hostname: 'lb-140-82-121-3-fra.github.com',
  ip: '140.82.121.3',
  ip_country: 'DE',
  network: { asn: 36459, name: 'GitHub, Inc.' },
  ip_domains: 7964,
  registered_on: '2007-10-09',
  expires_on: '2028-10-09',
  registrar: { id: 292, name: 'MarkMonitor Inc.', brand_name: 'MarkMonitor', page: 'https://netapi.com/whois-markmonitor-inc/' },
  whois_checked_on: '2026-11-17',
  last_seen: '2026-12-01',
  in_compromised_feed: false,
  top1m_rank: 11,
};

const LOOKUP_IP = {
  ip: '192.0.2.10',
  found: true,
  total: 431,
  limit: 1,
  page: 1,
  pages: 431,
  order: 'popularity',
  network: { asn: 26496, name: 'GoDaddy.com, LLC' },
  country: 'US',
  domains: [
    {
      domain: 'auctollo.com',
      hostname: '148.56.180.107.host.secureserver.net',
      dns: ['ns-1064.awsdns-05.org', 'ns-1860.awsdns-40.co.uk'],
      registrar: 'eNom',
      registered_on: '2009-08-30',
      expires_on: '2027-08-30',
      top1m_rank: 3979,
      in_compromised_feed: false,
      last_checked_on: '2026-11-24',
    },
    null,
  ],
  note: 'Up to 1,000 domains per address.',
};

const ctx = (overrides = {}) => ({
  config: { ...(overrides.config || {}) },
  secret: { ...(overrides.secret || {}) },
  bindings: { ...(overrides.bindings || {}) },
  limits: { timeoutMs: 2000, ...(overrides.limits || {}) },
  meta: { instance_id: 'inst', request_id: 'req' },
});

const response = (status, body) => ({
  ok: status >= 200 && status < 300,
  status,
  headers: { get: () => 'application/json' },
  text: async () => (typeof body === 'string' ? body : JSON.stringify(body)),
});

const calls = [];
const setFetch = (impl) => {
  globalThis.fetch = async (url, init) => {
    calls.push({ url: new URL(url), init });
    return impl(url, init);
  };
};

const expectGrpcError = async (fn, legacyCode, pattern) => {
  let caught;
  try { await fn(); } catch (err) { caught = err; }
  assert.ok(caught, 'expected function to reject');
  assert.ok(caught instanceof GrpcError);
  assert.equal(caught.legacyCode, legacyCode);
  assert.match(caught.message, new RegExp(`^${legacyCode}:`));
  if (pattern) assert.match(caught.message, pattern);
  return caught;
};

test.beforeEach(() => {
  calls.length = 0;
  console.log = () => {};
  console.error = () => {};
});
test.afterEach(() => {
  globalThis.fetch = originalFetch;
  console.log = originalConsoleLog;
  console.error = originalConsoleError;
});

test('service exports a handler for every method', () => {
  assert.equal(typeof service, 'object');
  for (const method of Object.values(METHODS)) assert.equal(typeof handlers[method], 'function');
});

test('CheckCompromised maps a listed domain and sends no token by default', async () => {
  setFetch(async () => response(200, COMPROMISED_DOMAIN));
  const result = await handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: ' phish.example ' } });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url.origin + calls[0].url.pathname, 'https://netapi.com/api-json/');
  assert.equal(calls[0].url.searchParams.get('method'), 'compromised-check');
  assert.equal(calls[0].url.searchParams.get('value'), 'phish.example');
  assert.equal(calls[0].init.method, 'GET');
  assert.equal(calls[0].init.headers.Authorization, undefined);
  assert.equal(result.listedNow, true);
  assert.equal(result.listedEver, true);
  assert.equal(result.threatType, 'cert-polska');
  assert.equal(result.blockReason, 'hole.cert.pl');
  assert.equal(result.firstSeen, '2025-10-28');
  assert.deepEqual(result.registrar, { id: 2487, name: 'Internet Domain Service BS Corp', brandName: 'Internet.bs', page: 'https://netapi.com/whois-internet-domain-service-bs-corp/' });
  assert.match(result.source, /CC BY 4\.0/);
});

test('CheckCompromised maps an IP answer with null fields', async () => {
  setFetch(async () => response(200, COMPROMISED_IP));
  const result = await handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), req: { value: '198.51.100.7' } });
  assert.equal(result.type, 'ip');
  assert.equal(result.threatType, '');
  assert.equal(result.registrar, undefined);
  assert.equal(result.blockReason, 'NetAPI network sensors: brute force');
});

test('CheckCompromised sends the optional token and uses the request value when the answer has none', async () => {
  setFetch(async () => response(200, { listed_now: false }));
  const result = await handlers[METHODS.CHECK_COMPROMISED]({ ...ctx({ secret: { apiToken: ' tok-123 ' } }), request: { value: { value: 'example.com' } } });
  assert.equal(calls[0].init.headers.Authorization, 'Bearer tok-123');
  assert.equal(result.value, 'example.com');
  assert.equal(result.listedNow, false);
});

test('CheckCompromised validates value', async () => {
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: {} }), 'INVALID_ARGUMENT', /value is required/);
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'a'.repeat(2049) } }), 'INVALID_ARGUMENT', /at most/);
  assert.equal(calls.length, 0);
});

test('GetDomainRank maps a ranked and an unranked domain', async () => {
  setFetch(async () => response(200, RANK));
  const ranked = await handlers[METHODS.GET_DOMAIN_RANK]({ ...ctx(), request: { domain: 'GitHub.com.' } });
  assert.equal(calls[0].url.searchParams.get('method'), 'domain-rank');
  assert.equal(calls[0].url.searchParams.get('domain'), 'github.com');
  assert.deepEqual(ranked, { domain: 'github.com', inTop1m: true, rank: 11, tld: 'com', rankInTld: 10, tldSitesInTop1m: 421805, snapshotDate: '2026-12-17' });

  setFetch(async () => response(200, { in_top_1m: false, rank: null, rank_in_tld: null, tld: 'com' }));
  const unranked = await handlers[METHODS.GET_DOMAIN_RANK]({ ...ctx(), request: { domain: 'unranked-example.com' } });
  assert.equal(unranked.domain, 'unranked-example.com');
  assert.equal(unranked.inTop1m, false);
  assert.equal(unranked.rank, 0);
});

test('GetDomainRank validates domain', async () => {
  await expectGrpcError(() => handlers[METHODS.GET_DOMAIN_RANK]({ ...ctx(), request: {} }), 'INVALID_ARGUMENT', /domain is required/);
  await expectGrpcError(() => handlers[METHODS.GET_DOMAIN_RANK]({ ...ctx(), request: { domain: 'https://example.com/x' } }), 'INVALID_ARGUMENT', /domain name/);
  await expectGrpcError(() => handlers[METHODS.GET_DOMAIN_RANK]({ ...ctx(), request: { domain: 'localhost' } }), 'INVALID_ARGUMENT');
});

test('LookupDomain needs the apiToken secret and makes no request without it', async () => {
  setFetch(async () => response(200, LOOKUP_DOMAIN));
  await expectGrpcError(() => handlers[METHODS.LOOKUP_DOMAIN]({ ...ctx(), request: { domain: 'github.com' } }), 'FAILED_PRECONDITION', /apiToken/);
  assert.equal(calls.length, 0);
});

test('LookupDomain maps the full answer', async () => {
  setFetch(async () => response(200, LOOKUP_DOMAIN));
  const result = await handlers[METHODS.LOOKUP_DOMAIN]({ ...ctx({ secret: { apiToken: 'tok' } }), request: { domain: 'github.com' } });
  assert.equal(calls[0].url.searchParams.get('method'), 'lookup-domain');
  assert.equal(calls[0].init.headers.Authorization, 'Bearer tok');
  assert.equal(result.found, true);
  assert.deepEqual(result.dns, ['dns1.p08.nsone.net', 'dns2.p08.nsone.net']);
  assert.deepEqual(result.dnsProvider, { name: 'IBM NS1', page: 'https://netapi.com/dns-ibm-ns-1/', domains: 3556040 });
  assert.deepEqual(result.network, { asn: 36459, name: 'GitHub, Inc.' });
  assert.equal(result.ipDomains, 7964);
  assert.equal(result.registrar.brandName, 'MarkMonitor');
  assert.equal(result.registeredOn, '2007-10-09');
  assert.equal(result.expiresOn, '2028-10-09');
  assert.equal(result.top1mRank, 11);
  assert.equal(result.inCompromisedFeed, false);
});

test('LookupDomain maps a domain that is not in the data', async () => {
  setFetch(async () => response(200, { domain: 'unknown-example.com', tld: 'com', found: false, note: 'Not in the data.' }));
  const result = await handlers[METHODS.LOOKUP_DOMAIN]({ ...ctx({ bindings: { api_token: 'tok' } }), request: { domain: 'unknown-example.com' } });
  assert.equal(result.found, false);
  assert.deepEqual(result.dns, []);
  assert.equal(result.dnsProvider, undefined);
  assert.equal(result.network, undefined);
  assert.equal(result.note, 'Not in the data.');
});

test('LookupIP maps domains and passes limit and page', async () => {
  setFetch(async () => response(200, LOOKUP_IP));
  const result = await handlers[METHODS.LOOKUP_IP]({ ...ctx({ secret: { apiToken: 'tok' } }), request: { ip: '192.0.2.10', limit: 10, page: 2 } });
  assert.equal(calls[0].url.searchParams.get('method'), 'lookup-ip');
  assert.equal(calls[0].url.searchParams.get('ip'), '192.0.2.10');
  assert.equal(calls[0].url.searchParams.get('limit'), '10');
  assert.equal(calls[0].url.searchParams.get('page'), '2');
  assert.equal(result.total, 431);
  assert.equal(result.pages, 431);
  assert.equal(result.country, 'US');
  assert.equal(result.domains.length, 1);
  assert.deepEqual(result.domains[0], {
    domain: 'auctollo.com',
    hostname: '148.56.180.107.host.secureserver.net',
    dns: ['ns-1064.awsdns-05.org', 'ns-1860.awsdns-40.co.uk'],
    registrar: 'eNom',
    registeredOn: '2009-08-30',
    expiresOn: '2027-08-30',
    top1mRank: 3979,
    inCompromisedFeed: false,
    lastCheckedOn: '2026-11-24',
  });
});

test('LookupIP leaves limit and page to the API when not set, and accepts registrar objects', async () => {
  setFetch(async () => response(200, { found: true, domains: [{ domain: 'a.example', registrar: { name: 'Registrar A' } }] }));
  const result = await handlers[METHODS.LOOKUP_IP]({ ...ctx({ secret: { apiToken: 'tok' } }), request: { ip: '192.0.2.10', limit: 0 } });
  assert.equal(calls[0].url.searchParams.has('limit'), false);
  assert.equal(calls[0].url.searchParams.has('page'), false);
  assert.equal(result.ip, '192.0.2.10');
  assert.equal(result.domains[0].registrar, 'Registrar A');
});

test('LookupIP validates ip, limit and page', async () => {
  const withToken = ctx({ secret: { apiToken: 'tok' } });
  await expectGrpcError(() => handlers[METHODS.LOOKUP_IP]({ ...withToken, request: {} }), 'INVALID_ARGUMENT', /ip is required/);
  await expectGrpcError(() => handlers[METHODS.LOOKUP_IP]({ ...withToken, request: { ip: '2001:db8::1' } }), 'INVALID_ARGUMENT', /IPv4/);
  await expectGrpcError(() => handlers[METHODS.LOOKUP_IP]({ ...withToken, request: { ip: '192.0.2.10', limit: 1001 } }), 'INVALID_ARGUMENT', /limit/);
  await expectGrpcError(() => handlers[METHODS.LOOKUP_IP]({ ...withToken, request: { ip: '192.0.2.10', page: -1 } }), 'INVALID_ARGUMENT', /page/);
  await expectGrpcError(() => handlers[METHODS.LOOKUP_IP]({ ...ctx(), request: { ip: '192.0.2.10' } }), 'FAILED_PRECONDITION');
});

test('maps NetAPI JSON errors to gRPC codes', async () => {
  const cases = [
    [401, { error: { code: 'invalid_token', message: 'The token is not valid.' } }, 'UNAUTHENTICATED', /invalid_token: The token is not valid\./],
    [403, { error: { code: 'invalid_token', message: 'Incorrect token' } }, 'UNAUTHENTICATED', /invalid_token: Incorrect token/],
    [403, { error: { code: 'missing_token' } }, 'UNAUTHENTICATED', /missing_token$/],
    [403, { error: { code: 'plan_too_low', message: 'Plan.' } }, 'PERMISSION_DENIED', /plan_too_low/],
    [404, { error: { code: 'unknown_method' } }, 'NOT_FOUND', /unknown_method$/],
    [429, { error: { code: 'rate_limited', message: 'Too many requests.', retry_after: 60 } }, 'RESOURCE_EXHAUSTED', /retry after 60 s/],
    [429, { error: { code: 'rate_limited' } }, 'RESOURCE_EXHAUSTED', /rate_limited$/],
    [400, { error: { code: 'invalid_domain', message: 'Bad\ndomain' } }, 'INVALID_ARGUMENT', /invalid_domain: Bad domain/],
    [503, { error: { code: 'unavailable' } }, 'UNAVAILABLE', /unavailable/],
    [502, '<html>bad gateway</html>', 'UNAVAILABLE', /http_502/],
  ];
  for (const [status, body, code, pattern] of cases) {
    setFetch(async () => response(status, body));
    await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), code, pattern);
  }
});

test('maps network failures and timeouts without leaking their details', async () => {
  setFetch(async () => { throw new Error('getaddrinfo ENOTFOUND secret.internal'); });
  const failed = await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), 'UNAVAILABLE');
  assert.doesNotMatch(failed.message, /secret\.internal|ENOTFOUND/);

  setFetch(async () => { const err = new Error('aborted'); err.name = 'AbortError'; throw err; });
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), 'UNAVAILABLE', /timed out after 2000 ms/);
});

test('rejects invalid JSON and oversized answers, accepts an empty body', async () => {
  setFetch(async () => response(200, 'not json'));
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), 'UNKNOWN', /not valid JSON/);

  setFetch(async () => response(200, 'x'.repeat((4 << 20) + 1)));
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), 'UNAVAILABLE', /too large/);

  // A streamed body is cut off at the limit instead of being read in full first.
  let pulled = 0;
  const chunk = new Uint8Array(1 << 20).fill(120);
  setFetch(async () => new Response(new ReadableStream({
    pull(c) { pulled += 1; if (pulled > 64) { c.close(); return; } c.enqueue(chunk); },
  }), { status: 200 }));
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), 'UNAVAILABLE', /too large/);
  assert.ok(pulled <= 6, `read ${pulled} MiB before stopping`);

  setFetch(async () => new Response('{}', { status: 200, headers: { 'content-length': String((4 << 20) + 1) } }));
  await expectGrpcError(() => handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } }), 'UNAVAILABLE', /too large/);

  setFetch(async () => new Response(JSON.stringify({ value: 'example.com', listed: false }), { status: 200 }));
  await handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } });

  setFetch(async () => response(200, ''));
  const result = await handlers[METHODS.CHECK_COMPROMISED]({ ...ctx(), request: { value: 'example.com' } });
  assert.equal(result.value, 'example.com');
  assert.equal(result.listedNow, false);
});

test('uses the configured API URL and rejects unsafe schemes', async () => {
  setFetch(async () => response(200, RANK));
  await handlers[METHODS.GET_DOMAIN_RANK]({ ...ctx({ config: { baseUrl: 'http://127.0.0.1:1234/api-json/' } }), request: { domain: 'github.com' } });
  assert.equal(calls[0].url.origin + calls[0].url.pathname, 'http://127.0.0.1:1234/api-json/');
  assert.throws(() => _test.resolveBaseUrl({ baseUrl: 'file:///etc/passwd' }), /INVALID_ARGUMENT/);
  assert.throws(() => _test.resolveBaseUrl({ baseUrl: 'not a URL' }), /INVALID_ARGUMENT/);
  assert.equal(_test.resolveBaseUrl({}).toString(), 'https://netapi.com/api-json/');
});

test('helpers: timeout, token, network and registrar mapping', () => {
  assert.equal(_test.resolveTimeoutMs({ limits: {} }, {}), 15000);
  assert.equal(_test.resolveTimeoutMs({ limits: {} }, { timeoutMs: 5000 }), 5000);
  assert.equal(_test.resolveTimeoutMs({ limits: { timeoutMs: 999999 } }, {}), 120000);
  assert.equal(_test.resolveTimeoutMs({ limits: { timeoutMs: -1 } }, {}), 15000);
  assert.equal(_test.resolveToken({}), '');
  assert.equal(_test.resolveToken({ api_token: 'x' }), 'x');
  assert.deepEqual(_test.mapNetwork({ asn: 'AS13335', name: 'Cloudflare' }), { asn: 13335, name: 'Cloudflare' });
  assert.deepEqual(_test.mapNetwork({ asn: null }), { asn: 0, name: '' });
  assert.equal(_test.mapNetwork('x'), undefined);
  assert.equal(_test.mapRegistrar(42), undefined);
  assert.deepEqual(_test.mapRegistrar('eNom'), { id: 0, name: 'eNom', brandName: '', page: '' });
  assert.equal(_test.unwrapString({ value: { value: 'x' } }), 'x');
  assert.equal(_test.unwrapString(null), '');
  let deep = 'x';
  for (let i = 0; i < 12; i += 1) deep = { value: deep };
  assert.equal(_test.unwrapString(deep), '');
  assert.equal(_test.parseJson('  '), null);
  assert.equal(_test.optionalPositiveInt('', 'limit', 10), undefined);
  assert.equal(_test.optionalPositiveInt(3, 'page'), 3);
  const err = _test.errorWithCode('NOT_A_CODE', 'x');
  assert.ok(err instanceof GrpcError);
});

test('resolveCallContext merges config, secret and bindings', () => {
  const resolved = _test.resolveCallContext({ config: { a: 1, b: 1 }, secret: { b: 2 }, bindings: { c: 3 }, request: { x: 1 } });
  assert.deepEqual(resolved.bindings, { a: 1, b: 2, c: 3 });
  assert.deepEqual(resolved.req, { x: 1 });
  assert.deepEqual(resolved.limits, {});
  assert.deepEqual(_test.resolveCallContext().req, {});
});

test('logs fall back when a payload cannot be serialized', () => {
  const seen = [];
  console.log = (...args) => seen.push(args);
  console.error = (...args) => seen.push(args);
  const cyclic = {};
  cyclic.self = cyclic;
  _test.logInfo('x', cyclic);
  _test.logError('x', cyclic);
  assert.equal(seen.length, 2);
  assert.equal(seen[0][1], cyclic);
});
