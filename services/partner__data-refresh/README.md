# Partner Data Refresh

Controlled host-side service for two fixed single-find data refreshes:

| Method | Fixed script | Writes |
|---|---|---|
| `partner.data_refresh.v1.PartnerDataRefresh/RunPartnerHealthRefresh` | `refresh_partner_health.py refresh` | `mobile-partner-intel/references/partner-health-data.csv` + `partner-health-data.meta.json` |
| `partner.data_refresh.v1.PartnerDataRefresh/RunPlazaKnowledgeSync` | `refresh_plaza_knowledge.py sync` | `百智办公资料广场` index/sections/source + `partner-material-knowledge` mirror |

Both RPC requests carry only `dryRun`. Script paths, commands and target
directories are fixed in the host service; nothing in the request is turned into
a path, shell command or arbitrary argument. The service must be bound only to
the `openclaw-scheduled-writes` capset (tzz). `main`/单找找 must not receive it.

`partner-health-data.csv` is refreshed only from the newest **published**
Partner Dashboard batch (STEP5 manifest + combined DASHBOARD_INDEX manifest +
successful DWS delivery) and fails closed on hash/schema/date/drop anomalies.
`partner-level-progress.csv` is never modified because the weekly batch has no
signing date.

`RunPlazaKnowledgeSync` only downloads the SPA HTML+JS bundle when the bundle
hash changed; full attachment refresh runs in a private staging tree and is
promoted atomically with rollback on failure. Existing compact mirror scripts
are preserved byte-for-byte during a full sync. Production currently binds only
this knowledge method for `tzz`; `RunPartnerHealthRefresh` remains unbound and
untriggered until the partner data gaps are resolved.
