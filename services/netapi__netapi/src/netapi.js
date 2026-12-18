import net from 'node:net';
import { GrpcError, grpcStatus } from '@chaitin-ai/octobus-sdk';

// NetAPI JSON API: https://netapi.com/help/api/
//   GET https://netapi.com/api-json/?method=<method>&<parameters>
// compromised-check and domain-rank need no token. lookup-domain and lookup-ip
// need an API token (a free account is enough), sent as "Authorization: Bearer".
// Errors come back as JSON with the HTTP status:
//   {"error": {"code": "missing_token", "message": "...", "retry_after": 60}}

// ---- Method paths ----

export const METHODS = {
  CHECK_COMPROMISED: 'netapi.v1.NetApiService/CheckCompromised',
  GET_DOMAIN_RANK: 'netapi.v1.NetApiService/GetDomainRank',
  LOOKUP_DOMAIN: 'netapi.v1.NetApiService/LookupDomain',
  LOOKUP_IP: 'netapi.v1.NetApiService/LookupIP',
};

// ---- Constants ----

const API_BASE = 'https://netapi.com/api-json/';
const SDK_REF = 'NetAPI';
const DEFAULT_TIMEOUT_MS = 15000;
const MAX_TIMEOUT_MS = 120000;
const MAX_VALUE_LENGTH = 2048;
const MAX_LOOKUP_LIMIT = 1000;
const MAX_RESPONSE_BYTES = 4 << 20;
const DOMAIN_RE = /^(?=.{1,253}$)(?:[a-z0-9_](?:[a-z0-9_-]{0,61}[a-z0-9])?\.)+[a-z0-9-]{2,63}$/i;

// ---- Error helpers ----

const grpcCodeFor = (code) => ({
  FAILED_PRECONDITION: grpcStatus.FAILED_PRECONDITION,
  INVALID_ARGUMENT: grpcStatus.INVALID_ARGUMENT,
  NOT_FOUND: grpcStatus.NOT_FOUND,
  PERMISSION_DENIED: grpcStatus.PERMISSION_DENIED,
  RESOURCE_EXHAUSTED: grpcStatus.RESOURCE_EXHAUSTED,
  UNAUTHENTICATED: grpcStatus.UNAUTHENTICATED,
  UNAVAILABLE: grpcStatus.UNAVAILABLE,
  UNKNOWN: grpcStatus.UNKNOWN,
})[code] ?? grpcStatus.UNKNOWN;

const errorWithCode = (code, message) => {
  const err = new GrpcError(grpcCodeFor(code), `${code}: ${message}`);
  err.legacyCode = code;
  return err;
};

// ---- Value helpers ----

const hasOwn = (obj, key) => Object.prototype.hasOwnProperty.call(obj ?? {}, key);
const firstDefined = (...values) => values.find((v) => v !== undefined && v !== null);

const unwrapString = (source, depth = 0) => {
  if (depth > 10) return '';
  if (source === undefined || source === null) return '';
  if (typeof source === 'object' && hasOwn(source, 'value')) return unwrapString(source.value, depth + 1);
  return String(source);
};

const str = (value) => (value === undefined || value === null ? '' : String(value));
const int = (value) => {
  const n = Number(value);
  return Number.isFinite(n) ? Math.trunc(n) : 0;
};
const bool = (value) => value === true;
const strList = (value) => (Array.isArray(value) ? value.map(str).filter(Boolean) : []);

// API codes are safe to show, free text from upstream is cut short.
const safeText = (value) => str(value).replace(/[\r\n\t]+/g, ' ').slice(0, 200);

const logInfo = (action, payload) => {
  const prefix = `[${SDK_REF}][${action}]`;
  try { console.log(prefix, JSON.stringify(payload)); } catch { console.log(prefix, payload); }
};

const logError = (action, payload) => {
  const prefix = `[${SDK_REF}][${action}]`;
  try { console.error(prefix, JSON.stringify(payload)); } catch { console.error(prefix, payload); }
};

// ---- Request validation ----

const normalizeDomain = (raw) => {
  const domain = unwrapString(raw).trim().toLowerCase().replace(/\.$/, '');
  if (!domain) throw errorWithCode('INVALID_ARGUMENT', 'domain is required');
  if (!DOMAIN_RE.test(domain)) throw errorWithCode('INVALID_ARGUMENT', 'domain must be a domain name such as example.com');
  return domain;
};

const normalizeValue = (raw) => {
  const value = unwrapString(raw).trim();
  if (!value) throw errorWithCode('INVALID_ARGUMENT', 'value is required');
  if (value.length > MAX_VALUE_LENGTH) throw errorWithCode('INVALID_ARGUMENT', `value must be at most ${MAX_VALUE_LENGTH} characters`);
  return value;
};

const normalizeIPv4 = (raw) => {
  const ip = unwrapString(raw).trim();
  if (!ip) throw errorWithCode('INVALID_ARGUMENT', 'ip is required');
  if (!net.isIPv4(ip)) throw errorWithCode('INVALID_ARGUMENT', 'ip must be an IPv4 address (NetAPI reverse IP is IPv4 only)');
  return ip;
};

const optionalPositiveInt = (value, name, max) => {
  if (value === undefined || value === null || value === '' || value === 0) return undefined;
  const n = Number(value);
  if (!Number.isInteger(n) || n < 1 || (max && n > max)) {
    throw errorWithCode('INVALID_ARGUMENT', max ? `${name} must be an integer from 1 to ${max}` : `${name} must be a positive integer`);
  }
  return n;
};

// ---- Context resolution ----

const mergedBindings = (ctx = {}) => ({ ...(ctx.config ?? {}), ...(ctx.secret ?? {}), ...(ctx.bindings ?? {}) });

const resolveCallContext = (ctx = {}) => ({
  ...ctx, bindings: mergedBindings(ctx), limits: ctx.limits ?? {}, req: ctx.req ?? ctx.request ?? {},
});

const resolveTimeoutMs = (ctx = {}, bindings = {}) => {
  const value = Number(firstDefined(ctx.limits?.timeoutMs, bindings.timeoutMs, DEFAULT_TIMEOUT_MS));
  if (!Number.isFinite(value) || value <= 0) return DEFAULT_TIMEOUT_MS;
  return Math.min(Math.floor(value), MAX_TIMEOUT_MS);
};

const resolveBaseUrl = (bindings = {}) => {
  const raw = String(bindings.baseUrl || API_BASE).trim();
  let url;
  try { url = new URL(raw); } catch { throw errorWithCode('INVALID_ARGUMENT', 'baseUrl must be a valid URL'); }
  if (url.protocol !== 'https:' && url.protocol !== 'http:') {
    throw errorWithCode('INVALID_ARGUMENT', 'baseUrl must use http or https');
  }
  return url;
};

const resolveToken = (bindings = {}) => str(firstDefined(bindings.apiToken, bindings.api_token)).trim();

// ---- HTTP ----

const parseJson = (text) => {
  if (!String(text || '').trim()) return null;
  try { return JSON.parse(text); } catch { return undefined; }
};

const AUTH_ERROR_CODES = new Set(['missing_token', 'invalid_token']);

// Reads the body chunk by chunk and stops as soon as it passes MAX_RESPONSE_BYTES, so an oversized answer
// never has to fit in memory first.
const readLimitedText = async (res, controller) => {
  const declared = Number(res.headers.get('content-length'));
  if (Number.isFinite(declared) && declared > MAX_RESPONSE_BYTES) {
    controller.abort();
    throw errorWithCode('UNAVAILABLE', 'NetAPI response is too large');
  }
  if (!res.body || typeof res.body.getReader !== 'function') {
    const text = typeof res.text === 'function' ? await res.text() : '';
    if (Buffer.byteLength(text) > MAX_RESPONSE_BYTES) throw errorWithCode('UNAVAILABLE', 'NetAPI response is too large');
    return text;
  }
  const reader = res.body.getReader();
  const chunks = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    total += value.byteLength;
    if (total > MAX_RESPONSE_BYTES) {
      await reader.cancel().catch(() => {});
      controller.abort();
      throw errorWithCode('UNAVAILABLE', 'NetAPI response is too large');
    }
    chunks.push(value);
  }
  return Buffer.concat(chunks.map((c) => Buffer.from(c.buffer, c.byteOffset, c.byteLength))).toString('utf8');
};

const upstreamError = (status, json) => {
  const apiCode = safeText(json?.error?.code) || `http_${status}`;
  const apiMessage = safeText(json?.error?.message);
  const detail = apiMessage ? `${apiCode}: ${apiMessage}` : apiCode;
  // NetAPI answers a wrong token with 403 as well as 401, so the error code decides first.
  if (status === 401 || AUTH_ERROR_CODES.has(apiCode)) return errorWithCode('UNAUTHENTICATED', `NetAPI ${detail}`);
  if (status === 403) return errorWithCode('PERMISSION_DENIED', `NetAPI ${detail}`);
  if (status === 404) return errorWithCode('NOT_FOUND', `NetAPI ${detail}`);
  if (status === 429) {
    const retryAfter = int(json?.error?.retry_after);
    return errorWithCode('RESOURCE_EXHAUSTED', `NetAPI ${detail}${retryAfter > 0 ? ` (retry after ${retryAfter} s)` : ''}`);
  }
  if (status >= 400 && status < 500) return errorWithCode('INVALID_ARGUMENT', `NetAPI ${detail}`);
  return errorWithCode('UNAVAILABLE', `NetAPI ${detail}`);
};

const callApi = async (method, params, { bindings, timeoutMs, token }) => {
  const url = resolveBaseUrl(bindings);
  url.searchParams.set('method', method);
  for (const [name, value] of Object.entries(params)) {
    if (value !== undefined && value !== null && value !== '') url.searchParams.set(name, String(value));
  }
  const headers = { Accept: 'application/json', 'User-Agent': 'octobus-netapi/0.1' };
  if (token) headers.Authorization = `Bearer ${token}`;

  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  let res;
  let text;
  try {
    res = await fetch(url.toString(), { method: 'GET', headers, signal: controller.signal, redirect: 'error' });
    text = await readLimitedText(res, controller);
  } catch (err) {
    if (err instanceof GrpcError) throw err;
    if (err?.name === 'AbortError') throw errorWithCode('UNAVAILABLE', `NetAPI request timed out after ${timeoutMs} ms`);
    throw errorWithCode('UNAVAILABLE', 'NetAPI request failed');
  } finally {
    clearTimeout(timer);
  }
  const json = parseJson(text);
  if (!res.ok) throw upstreamError(res.status, json);
  if (json === undefined) throw errorWithCode('UNKNOWN', 'NetAPI response is not valid JSON');
  return json ?? {};
};

// ---- Response mapping ----

const mapRegistrar = (value) => {
  if (!value) return undefined;
  if (typeof value === 'string') return { id: 0, name: value, brandName: '', page: '' };
  if (typeof value !== 'object') return undefined;
  return { id: int(value.id), name: str(value.name), brandName: str(value.brand_name), page: str(value.page) };
};

const mapNetwork = (value) => {
  if (!value || typeof value !== 'object') return undefined;
  const asn = int(String(value.asn ?? '').replace(/^AS/i, ''));
  return { asn: asn > 0 ? asn : 0, name: str(value.name) };
};

const mapCompromised = (json, value) => ({
  value: str(json.value) || value,
  type: str(json.type),
  listedNow: bool(json.listed_now),
  listedEver: bool(json.listed_ever),
  matchedValue: str(json.matched_value),
  firstSeen: str(json.first_seen),
  lastSeen: str(json.last_seen),
  blockReason: str(json.block_reason),
  threatType: str(json.threat_type),
  registrar: mapRegistrar(json.registrar),
  note: str(json.note),
  source: str(json.source),
});

const mapRank = (json, domain) => ({
  domain: str(json.domain) || domain,
  inTop1m: bool(json.in_top_1m),
  rank: int(json.rank),
  tld: str(json.tld),
  rankInTld: int(json.rank_in_tld),
  tldSitesInTop1m: int(json.tld_sites_in_top_1m),
  snapshotDate: str(json.snapshot_date),
});

const mapLookupDomain = (json, domain) => {
  const provider = json.dns_provider && typeof json.dns_provider === 'object'
    ? { name: str(json.dns_provider.name), page: str(json.dns_provider.page), domains: int(json.dns_provider.domains) }
    : undefined;
  return {
    domain: str(json.domain) || domain,
    tld: str(json.tld),
    found: bool(json.found),
    dns: strList(json.dns),
    dnsProvider: provider,
    hostname: str(json.hostname),
    ip: str(json.ip),
    ipCountry: str(json.ip_country),
    network: mapNetwork(json.network),
    ipDomains: int(json.ip_domains),
    registeredOn: str(json.registered_on),
    expiresOn: str(json.expires_on),
    registrar: mapRegistrar(json.registrar),
    whoisCheckedOn: str(json.whois_checked_on),
    lastSeen: str(json.last_seen),
    inCompromisedFeed: bool(json.in_compromised_feed),
    top1mRank: int(json.top1m_rank),
    note: str(json.note),
  };
};

const mapIPDomain = (row = {}) => ({
  domain: str(row.domain),
  hostname: str(row.hostname),
  dns: strList(row.dns),
  registrar: typeof row.registrar === 'object' && row.registrar ? str(row.registrar.name) : str(row.registrar),
  registeredOn: str(row.registered_on),
  expiresOn: str(row.expires_on),
  top1mRank: int(row.top1m_rank),
  inCompromisedFeed: bool(row.in_compromised_feed),
  lastCheckedOn: str(row.last_checked_on),
});

const mapLookupIP = (json, ip) => ({
  ip: str(json.ip) || ip,
  found: bool(json.found),
  total: int(json.total),
  limit: int(json.limit),
  page: int(json.page),
  pages: int(json.pages),
  order: str(json.order),
  network: mapNetwork(json.network),
  country: str(json.country),
  domains: Array.isArray(json.domains) ? json.domains.filter((row) => row && typeof row === 'object').map(mapIPDomain) : [],
  note: str(json.note),
});

// ---- Handlers ----

const makeRuntime = (ctx = {}) => {
  const callCtx = resolveCallContext(ctx);
  const bindings = callCtx.bindings || {};
  const timeoutMs = resolveTimeoutMs(callCtx, bindings);
  const token = resolveToken(bindings);

  const run = async (action, method, params, { needsToken = false } = {}) => {
    if (needsToken && !token) {
      throw errorWithCode('FAILED_PRECONDITION', `${action} needs a NetAPI API token: set the apiToken secret of the instance (a free account at https://netapi.com/ is enough)`);
    }
    logInfo(`${action}:start`, params);
    try {
      const json = await callApi(method, params, { bindings, timeoutMs, token });
      logInfo(`${action}:success`, params);
      return json;
    } catch (err) {
      logError(`${action}:error`, { ...params, error: err.message });
      throw err;
    }
  };

  return {
    checkCompromised: async (req = {}) => {
      const value = normalizeValue(firstDefined(req.value));
      return mapCompromised(await run('CheckCompromised', 'compromised-check', { value }), value);
    },
    getDomainRank: async (req = {}) => {
      const domain = normalizeDomain(firstDefined(req.domain));
      return mapRank(await run('GetDomainRank', 'domain-rank', { domain }), domain);
    },
    lookupDomain: async (req = {}) => {
      const domain = normalizeDomain(firstDefined(req.domain));
      return mapLookupDomain(await run('LookupDomain', 'lookup-domain', { domain }, { needsToken: true }), domain);
    },
    lookupIP: async (req = {}) => {
      const ip = normalizeIPv4(firstDefined(req.ip));
      const limit = optionalPositiveInt(req.limit, 'limit', MAX_LOOKUP_LIMIT);
      const page = optionalPositiveInt(req.page, 'page');
      return mapLookupIP(await run('LookupIP', 'lookup-ip', { ip, limit, page }, { needsToken: true }), ip);
    },
  };
};

// ---- Exports ----

const handle = (name) => (ctx) => {
  const callCtx = resolveCallContext(ctx);
  return makeRuntime(callCtx)[name](callCtx.req);
};

export const handlers = {
  [METHODS.CHECK_COMPROMISED]: handle('checkCompromised'),
  [METHODS.GET_DOMAIN_RANK]: handle('getDomainRank'),
  [METHODS.LOOKUP_DOMAIN]: handle('lookupDomain'),
  [METHODS.LOOKUP_IP]: handle('lookupIP'),
};

export const _test = {
  errorWithCode,
  firstDefined,
  logError,
  logInfo,
  makeRuntime,
  mapNetwork,
  mapRegistrar,
  normalizeDomain,
  normalizeIPv4,
  normalizeValue,
  optionalPositiveInt,
  parseJson,
  resolveBaseUrl,
  resolveCallContext,
  resolveTimeoutMs,
  resolveToken,
  unwrapString,
  upstreamError,
};
