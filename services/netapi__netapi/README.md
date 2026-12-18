# NetAPI Service Package

OctoBus package for the public [NetAPI JSON API](https://netapi.com/help/api/) (`https://netapi.com/api-json/`): domain and IP reputation, website popularity and domain / reverse IP lookups.

`CheckCompromised` and `GetDomainRank` work without an API key. `LookupDomain` and `LookupIP` need a NetAPI API token: a free account at [netapi.com](https://netapi.com/) is enough (50 lookups a day).

## Methods

| RPC | NetAPI method | Token | Description |
|-----|---------------|-------|-------------|
| `CheckCompromised` | `compromised-check` | no | Checks a domain, hostname, URL or IPv4 address against the NetAPI compromised feeds. A domain: is it in the current list (`listedNow`) or the historical one (`listedEver`), with `threatType` (`cert-polska`, `sinkhole-ns`, `related-phishing`). An IP: seen by the NetAPI honeypot sensors in the last 48 hours (`listedNow`) or 30 days (`listedEver`), with `blockReason` such as `NetAPI network sensors: brute force`. Parent domains of a hostname are tried too (`matchedValue`) |
| `GetDomainRank` | `domain-rank` | no | Position of a domain in the NetAPI Top 1M (`rank`, 0 when not listed) and inside its TLD (`rankInTld`) |
| `LookupDomain` | `lookup-domain` | yes | Nameservers and DNS provider, IP, country, network (ASN), number of domains on the IP, registrar, registration / expiry dates, Top 1M rank, compromised flag |
| `LookupIP` | `lookup-ip` | yes | Domains hosted on an IPv4 address with nameservers, registrar, dates, Top 1M rank and compromised flag. `limit` 1-1000 (default 100, a free account gets the first 100) and `page` |

## Configuration

| Config field | Default | Description |
|--------------|---------|-------------|
| `baseUrl` | `https://netapi.com/api-json/` | JSON API URL. Override only for compatible gateways or testing |
| `timeoutMs` | `15000` | HTTP request timeout in milliseconds (capped at 120000) |

| Secret field | Required | Description |
|--------------|----------|-------------|
| `apiToken` | no | NetAPI API token, sent as `Authorization: Bearer <token>`. Needed for `LookupDomain` and `LookupIP`. Without it these two methods return `FAILED_PRECONDITION` and make no request |

## Errors

NetAPI answers errors as JSON (`{"error": {"code": "...", "message": "..."}}`). The API code and message are passed on in the gRPC error message:

| HTTP | gRPC status |
|------|-------------|
| 400 | `INVALID_ARGUMENT` |
| 401, or 403 with `missing_token` / `invalid_token` | `UNAUTHENTICATED` |
| 403 (`no_plan`, `plan_too_low`, ...) | `PERMISSION_DENIED` |
| 404 | `NOT_FOUND` |
| 429 (`rate_limited`, with `retry_after`) | `RESOURCE_EXHAUSTED` |
| 5xx, network error, timeout | `UNAVAILABLE` |

## Rate limits

Requests are counted per IP address without a token and per account with one, and reset at 00:00 UTC. A free account gets 50 domain / IP lookups a day. The limits of every method group are listed under [Request limits](https://github.com/coderockers/netapi/blob/main/endpoints/json-api.md#request-limits). A limit that is reached returns `RESOURCE_EXHAUSTED` with the `retry_after` seconds.

All methods are read-only. The compromised feeds are published under CC BY 4.0.

## Usage

```bash
octobus service import netapi ./services/netapi__netapi

# No token: CheckCompromised and GetDomainRank
octobus instance create netapi-test --service netapi

# With a token: all four methods
octobus instance create netapi-token --service netapi \
  --secret-json '{"apiToken":"<your NetAPI API token>"}'

octobus capset create threat-intel --name Threat-Intel
octobus capset add-instance threat-intel netapi-test

curl -X POST \
  'http://127.0.0.1:9000/capsets/threat-intel/connect/netapi-test/netapi.v1.NetApiService/CheckCompromised' \
  -H 'Content-Type: application/json' \
  -d '{"value":"example.com"}'

curl -X POST \
  'http://127.0.0.1:9000/capsets/threat-intel/connect/netapi-test/netapi.v1.NetApiService/GetDomainRank' \
  -H 'Content-Type: application/json' \
  -d '{"domain":"github.com"}'
```
