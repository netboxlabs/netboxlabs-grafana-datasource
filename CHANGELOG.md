# Changelog

## Unreleased

- **Alert tables leave out a row with no value.** It evaluated as 0, so a rule
  testing for zero or a low threshold fired on every row nobody filled in. A
  value that isn't a number now fails the query and names the field.
- **Panels show every notice.** Grafana's panel header keeps one notice per
  severity, so a second note hid the first. Notes of one severity now share a
  notice, and alert tables carry theirs too.
- **The query editor reads the datasource's settings on Grafana 12.3 to 13.0.**
  Those versions don't pass them on, so fast paging left Sort by unlocked.
- **A query refuses a filter NetBox doesn't know.** NetBox ignores one and
  returns every row, so a misspelled filter widened a panel, a variable, a count
  alert, a topology or an IP-enrichment scope to the whole table. The query now
  fails, naming the filter. So does a true-or-false filter given a value NetBox
  would drop, such as `1`, or both values: _is empty_ beside _has any value_ on
  one field, or a variable's All unless its Custom all value is `$__all`. A
  scope also refuses a paging or shaping parameter that would cost it
  addresses, such as `offset` or `fields`. On a slow NetBox, other queries send
  the filter unchecked after 2 s; a scope waits, and fails if NetBox can't
  answer in time. A scope asks again about a custom field's filter each time,
  so one deleted meanwhile is refused at once.
- **A filter value NetBox refuses, or a branch it doesn't have, is the query's
  fault.** Such a query (an id of `abc`, say) failed with status 500, as if the
  datasource had broken. It is now a 400, and a refused value's message names
  the filter.
- **So is an object type NetBox doesn't have.** An objects or Count query on
  `dcim/nope`, or the singular `dcim/device`, failed with status 500. It is now
  a 400 naming the type. A URL with no NetBox API behind it still fails, and
  says to check the datasource URL.
- **A token that can't read NetBox's branch list says so.** Every branch query
  failed with status 500, calling a real branch unknown, since a name can't be
  turned into its schema id without the list. It is now a 400 that says to use
  the schema id or give the token view permission on branches.
- **A NetBox behind an IP allow list says so.** When the allow list refused
  Grafana's address, queries and Save & test reported "Authentication failed
  (check the API token)". They now name the allow list and the address to add.
- **IP enrichment's prefix fallback asks about the host.** A masked or
  IPv4-mapped input no longer misses the prefixes that hold the address.
- **An alert table that matches nothing evaluates empty, in both modes.** It
  used to fail with `value field … not found`.
- **The topology node graph says when it is partial**: the device limit and
  any links it could not read, as the Topology edges table already did.
- **Replica-cache mode** reads a replica-cache (v1.35+) instead of NetBox's
  REST API, for large instances. No annotations, contacts or branches.
- **Replica-cache filters are NetBox's**: names, lookups and meaning. A filter
  NetBox lacks (a device's `rack`) is refused naming `rack_id`, not ignored.
- **Replica-cache rows read and sort as NetBox's do**: choice labels (stored
  value in `<field>_value`), related objects' display text, NetBox's name order.
- **Replica-cache text matches have negations**, and _is empty_ finds null or
  blank values, both answered as NetBox does.
- **Replica-cache answers prefix `contains`**, NetBox's filter for the prefixes
  holding an address or prefix (replica-cache v1.39+).
- **Replica-cache results state their freshness**; the new **Max data age**
  setting makes alert rules and expressions refuse stale or unknown-age data.
- **Replica-cache links come from the replica's NetBox URL, or else the Browser
  URL**; with neither, a `display_url` column warns to set it.
- **Replica-cache warns of columns only NetBox computes** (`utilization`,
  `tags`…), and an alert table on one fails saying so.
- **Replica-cache answers `<ref>__<col>` columns, long id filters and
  `has_primary_ip`** as NetBox mode does, so one panel works in either mode.
- **Replica-cache filters on one tag by id** (`tag_id`) on devices, modules,
  module bays and module types, where the replica serves it.
- **Replica-cache filters and sorts decimals as numbers** where the replica
  marks them (rack weight, device position, site latitude…), and reads them
  as numbers, as NetBox mode does.
- **Topology, Topology edges and IP enrichment work in replica-cache mode.**
  Where cache mode differs from NetBox: `docs/REPLICA-CACHE.md`.

## 1.2.0 (2026-12-21)

- **Topology edges name the interface at each end.** Four new columns
  (`device_interface`, `device_interface_id`, `peer_interface`, `peer_interface_id`)
  tell parallel links apart. They add to a SQL expression's cell count, so a rule
  near the limit may need a narrower Device filter.
- **Go 1.27.5 and golang.org/x/net 0.64.0.** They fix six Go advisories from
  2026-12-08, all reachable from the backend's code.
- **Grafana plugin SDK for Go 0.303.3**, its latest release.

## 1.1.1 (2026-12-09)

- **Logs no longer carry NetBox's response body.** An upstream error is logged
  with its HTTP status and the request's URL, without the body or the query
  string.
- **The README covers installing, configuring and using the plugin.** Building
  it, its tests and the demo stack moved to `CONTRIBUTING.md`.
- **Go 1.27.4 and the Grafana plugin SDK for Go 0.303.1.** The catalog flags an SDK
  more than two months old.
- **npm dependencies updated for new advisories**: cross-spawn, dompurify,
  minimatch and websocket-driver. None is in the shipped frontend, which does
  not change.

## 1.1.0 (2026-12-03)

- **Change annotations can follow one object.** Scope an annotation to `$device`
  to see that device's changes, including its interfaces, cables, addresses,
  modules and services, each saying what changed. Journal entries can show
  alongside them. Changes to what's still attached are read by id, so a busy
  change log doesn't hide them; removals are checked in one page of it.
- **IP enrichment returns NetBox ids and the device's manufacturer.** New context
  fields: `address_id`, `device_id`, `vm_id`, `prefix_id`, `prefix_scope_type`
  (`dcim.site`, `dcim.region`, …) and `device_manufacturer`. `address_id`,
  `device_id` and `vm_id` come from the address record at no cost,
  `device_manufacturer` from the device request, and the `prefix_*` fields cost
  the prefix fallback they belong to.
- **A reference's own fields as columns.** An Objects query can return
  `<ref>__<col>` columns such as `device_type__manufacturer`, read from the same
  response, so a device's manufacturer needs no second query.
- **Long id filters are read in batches.** Filtering an Objects query by up to
  10,000 NetBox ids (for example the ids a dashboard's metrics carry) no longer
  overflows the URL, so the NetBox side can read only the objects a panel shows.
- **Secure SOCKS proxy switch on the settings page.** On self-hosted Grafana
  with a secure SOCKS5 data source proxy, the datasource can be routed through
  it from the settings page. Grafana Cloud's PDC network selector appears once
  Grafana lists the plugin; until then, route it over the API (see the README).
- **Proxy failures say so.** When a request fails at the proxy or the PDC agent,
  Save & test and panels say "through the secure socks proxy" instead of
  blaming the NetBox URL, and refused credentials name
  `secureSocksProxyUsername`.
- **Proxy settings that break routing are refused.** A non-string
  `secureSocksProxyUsername` made every request fail, and an
  `enableSecureSocksProxy` written as `"true"` or `"yes"` left the proxy silently
  off; both are now reported by name.
- **Editing the API token keeps the page's other unsaved secrets.**
- **The API token stays on the configured NetBox URL.** Paging and object-type
  discovery no longer follow URLs NetBox writes into its responses, which behind
  a proxy can name another host or plain http. Redirects off the configured URL
  are refused, except http to https on the same host.
- **Branch caches stay bounded.** Without netbox-branching, a new branch value no
  longer adds a cache entry and downloads the OpenAPI schema again.
- **Built against Grafana 13.3's packages and React 19.** The shipped plugin is
  unchanged and still runs on Grafana 12.3 and later.
- **Recording-rule recipe fixed.** Alerts built on the recipe in
  `docs/alerting/rule-time-join.md` no longer go into error for minutes after a
  device's site, role or tenant changes, and the recipe states its limits.
- **Go 1.26.11, `golang.org/x/net` 0.62.0, `klauspost/compress` 1.20.2 and
  OpenTelemetry 1.47.0**, for the Go security advisories of 2026-10-08 to
  2026-11-13 (GO-2026-6599, 6600, 6603, 6605, 6607, 6608, 6610–6613, 6617,
  6809, 6859, 6860, 6865, 6866 and GHSA-q7gw-24fr-5p69).
- **npm dependencies updated for new advisories**: zod, basic-ftp, cross-spawn,
  dompurify, fast-uri, glob, i18next, ip-address, minimatch, qs,
  serialize-javascript, terser, websocket-driver and ws. None is in the shipped
  frontend, which does not change.

## 1.0.3 (2026-10-06)

- **Build dependencies updated for new advisories.** `source-map-js` 1.2.2 fixes
  a high-severity denial of service (CVE-2026-93749) and
  `postcss-selector-parser` 7.1.6 a medium one. `sprintf-js` has no fixed
  release; its advisory is recorded in `osv-scanner.toml` with the reasoning.
  All three are build and test tooling only and are not part of the shipped
  plugin, so the plugin itself does not change.

## 1.0.2 (2026-10-02)

- **The topology hint follows the Grafana theme.** The help text under the
  _Topology_ and _Topology edges_ query types was styled with fixed inline
  values; it now takes its colour, size and spacing from the Grafana theme, so
  it reads as secondary text in light and dark alike.
- **The plugin is signed**, so Grafana loads it without allowing unsigned
  plugins.

## 1.0.1 (2026-09-25)

- **Connection failures no longer print the target's address.** _Save & test_
  and query errors for an unreachable NetBox said what kind of failure it was
  by quoting the raw transport error — including the host and port NetBox
  listens on. They now name the cause as a category (hostname not resolved,
  connection refused, timed out, certificate not verified, response not JSON)
  with what to check; the raw error stays in the Grafana server log.

- **IP enrichment has a second source: a NetBox scope.** The query took its
  IPs as input, which an alert rule cannot supply — rules have no variables and
  one query cannot read another's output — so a rule over an IP-only metric
  (flows, poller targets) could not ask "whose IP is this?". **Source: NetBox
  scope** lists every address NetBox holds under the query's filter rows
  (`ipam/ip-addresses` filters: a prefix, a VRF, a tenant…) and returns
  one row per distinct host with the same columns, so a rule joins the metric's
  IP against it in a SQL expression. A scope that overflows its Limit fails a
  rule, and a query feeding an expression, rather than joining on a subset; a
  dashboard keeps the partial table with a notice. Recipe:
  `docs/alerting/ip-only-metrics.md`, including the `COALESCE` that an unmatched
  `LEFT JOIN` row needs on Grafana 13.0.2.

## 1.0.0 (2026-09-18)

Initial release of the NetBox data source for Grafana.

- Compatibility statement: NetBox ≥ 4.2 (validated 4.2 → 4.6 via `demo/compat-check.sh`),
  Grafana ≥ 12.3.
- **A NetBox query that feeds an expression fails on a partial result.** A
  server-side expression (SQL, math, reduce) drops its input frame's notices, as
  alert evaluation does, so a NetBox result cut off by its row limit reached the
  panel as a plausible wrong number: a SQL join at limit 5 over 15 devices
  reported `AMS1: 5` and said nothing. Queries marked `X-Grafana-From-Expr`, which
  Grafana's frontend sets on every panel that contains an expression and a
  backend calling `/api/ds/query` can set itself, now refuse a truncated, capped
  or degraded result in the objects, IP-enrichment and topology-edges queries,
  with a message that names the gap. Plain dashboard queries are unchanged:
  partial beats none, with a notice. One caveat: the browser sets the header
  for the whole panel, so a NetBox table drawn directly in a panel that also
  holds an expression is held to the same standard, and it also gets a full
  count rather than fast paging. Raise its Limit or give it a panel of its
  own. See "Joining in a SQL expression" in `docs/RECIPES.md`.
- **`$__all` as a filter value means no filter.** A variable set to All is
  expanded into every option as a repeated NetBox parameter, which on a large
  variable is a very long URL and a slow query to say nothing. A filter row whose
  value is exactly `$__all` is now dropped instead, in panel queries and in the
  query resource behind chained variables, so a dashboard author can set a
  variable's Custom all value to `$__all` and a caller outside the browser can
  say All without a variable to expand. Opt-in by design: All is every option
  _on offer_, which for a chained or hand-written variable is not everything.
- e2e coverage for the SQL-expression path (a panel join, the truncation
  refusal, and an alert rule whose condition is the join) and for `$__all`
  surviving interpolation as a Custom all value. The e2e stack now assembles
  its own provisioning root instead of layering files over the shared one,
  which left empty stubs behind that the dev stack then failed to parse.
- **Alerting: pending period and flap damping** (`docs/ALERTING.md`). A new
  section on `for` and `keepFiringFor`, with the measured reason zero is the
  wrong default for a metric-backed rule and why a NetBox-state rule needs
  less; each metric recipe now says what its rule should carry, and notes
  that a label change restarts the pending period because it is a new
  instance. The provisioned examples no longer ship `for: 0s`: both wait one
  extra evaluation (`for` equal to their interval), and the offline-devices
  rule holds a device's instance for six missing evaluations (a count, not a
  duration: six guarantees a five-minute floor at the 1m interval, five would
  only guarantee four) — measured: keep-firing does not apply to a row a
  filter removed, the missing-series setting does — while the count rule,
  whose one number is always there, keeps firing for five minutes. Also noted: the file provisioner takes
  `keepFiringFor`, the HTTP API `keep_firing_for`, while missing-series is
  the reverse (`missing_series_evals_to_resolve` in the file,
  `missingSeriesEvalsToResolve` on the API), and the wrong spelling is
  silently dropped either way.
- **Custom-field columns are typed from their definition.** A `cf_*` column
  was typed by scanning its values, so a custom field set on no row in a
  result — every field, on the day it is created — had nothing to scan and
  fell back to a string column of empty strings, then flipped to a nullable
  number the moment one row was set. An alert rule comparing a metric against
  that column read `''` as 0 and fired the whole fleet: measured at 14 of 15
  devices on the demo stack. The data source now reads the custom-field
  definitions once per branch and declares Integer and Decimal fields as
  numbers and Boolean fields as booleans, so an unpopulated field arrives as a
  numeric column of nulls and `COALESCE` does what it says. The field picker
  reports the same type. Values still win where present, and a token that
  cannot read `extras` gets the old inference, logged once. Text, date and
  select fields are unchanged: their values already type as strings.
- **Alerting: thresholds that differ by device role, carried from NetBox**
  (`docs/alerting/thresholds-by-role.md`). One rule, one `COALESCE` — device
  override, then role default, then a literal — with the threshold as an Integer
  custom field so a change is a NetBox edit rather than a Grafana one. Explains
  the two-hop join the role's field needs, why the expression is wrapped in
  `NULLIF` and `CAST` anyway, and why the field must be Integer.
- **Alerting: don't alert on devices that are being retired**
  (`docs/alerting/lifecycle-suppression.md`). NetBox `status` as the suppression
  signal, for both NetBox-native rules (one `status not …` filter row; a
  comma-separated value is a list) and metric rules (the status in the rule's
  `CASE`, carried as a label). Names the default set and says plainly that
  `offline` is a choice. Measured why the suppression belongs in the `CASE` and
  not the `WHERE`: a device with no NetBox record has a `NULL` status, `NULL NOT
IN` is `NULL`, and `WHERE` drops it — silently unmonitored — where the `CASE`
  form keeps it firing as `unknown`.
- Object queries now ask NetBox to serialize only the properties the query
  actually reads (`?fields=`), instead of fetching whole objects and discarding
  most of them client-side. The result is unchanged — same columns, rows,
  values, deep links, join keys, variable lists and totals — but NetBox builds
  and sends far less: on a large instance a 500-object page shrinks by roughly
  five-fold, and end-to-end query time falls appreciably, more so the wider the
  object type. Queries
  that return **all** columns are unaffected, as is a query whose own filters
  use a NetBox filter named `fields`.
- Field-value suggestions for a column — the value dropdown in a filter row, and
  a variable query's list — now come from the column's own source
  once the object type is too large to read in one page: a foreign key is
  enumerated from its related endpoint and a choice field from the OpenAPI
  schema, instead of collecting whatever values happened to appear in an
  arbitrary page of objects. On a large instance that turned an arbitrary
  fraction of the sites — whichever ones device ordering happened to surface —
  into the sites themselves, and typing now narrows upstream so values past the
  first page are
  reachable at all. Object types small enough to read in one page are unchanged.
- **Fast paging** — a new data source setting, **off by default**, for NetBox
  instances holding millions of objects. Most of the time in a large list
  request goes on counting the matches; with this on, table panels page by
  object ID and NetBox skips the count entirely. Leave it off unless you have
  that problem, because what it costs applies at every instance size: rows come
  back in **ID order** rather than the object type's natural order (a truncated
  device table shows the lowest IDs, not the alphabetically first names), and
  **totals are unavailable**, so a truncated panel can only say "showing the
  first 100" instead of naming how many objects matched. Alert rules never take
  this path, whatever the setting says — every alert evaluation asks NetBox for
  the real total and the model's natural order, because a rule must not evaluate
  an arbitrary subset, and a missing total decodes as "nothing matched".
- An unfiltered query against an object type holding **more than a million
  objects** now returns an informational notice naming the count and asking you
  to add a filter. The largest page this data source will ever return is 10,000
  rows, so above that line no panel is showing you your data, and previously
  nothing said so. It cannot fire on a filtered query, or on anything smaller.
- **Prefix/IP utilization is now bounded by time.** `utilization`, `used` and
  `available` are measured per row, so a wide page of them can take longer than
  the panel is allowed — previously the query simply ran until Grafana's own
  timeout fired, leaving an error toast, an empty panel, and the upstream
  requests spent anyway. The measurement now stops once it has spent two thirds
  of the data source's **Timeout** setting (at most a minute). A fast NetBox
  measures every row, however many: the bundled demo does its whole prefix table
  in a fraction of a second. On a slow one, the rows not reached keep their
  place in the order and every other column, with only those three cells blank,
  and the panel reports how many of how many were measured. **An alert rule over
  these columns now fails on a capped result** instead of evaluating it, and
  names the row limit to lower to — an unmeasured prefix would otherwise
  evaluate as 0% used, which a "utilization above 90%" rule reads as healthy.
- **Utilization now states what it costs**, as an informational notice on the
  panel. NetBox publishes utilization on no list endpoint, so each of these
  three columns is worked out from that row's own child lookups: on the bundled
  demo stack, selecting them turns a four-prefix table from one NetBox request
  into eight, and a ten-prefix page on a large instance from one request into 34. That was invisible, and the conclusion a user reached was that the plugin
  is slow. **This is the one change here that a small instance will notice** —
  a prefix panel with these columns selected gains a notice it did not have
  before. Its rows, columns, values and request count are unchanged, and a table
  of `mark_utilized` ranges (which costs no requests) is charged nothing and
  told nothing.
- A utilization cell left blank because a **lookup failed** now says so in a
  warning notice, naming how many rows and why. Blank rendered exactly like a
  genuine zero, and the two are opposite conclusions: a prefix at 0% is free, a
  prefix that could not be measured might be full. The child lookups are also
  retried now, so the most common cause of a blank cell is no longer a blank
  cell.
- **Topology: edges are now fetched for the devices actually in the graph.** The
  cable and interface fetches ignored the query's own filters and read a fixed
  prefix of the whole database instead, so on a large NetBox a scoped topology
  could return all of its nodes and **no edges at all**, however densely cabled
  those devices are, with nothing to say why. A topology whose devices happened
  to fall inside that prefix — any small instance — was already correct and is
  unchanged; on a large one the edges now arrive from a scoped request rather
  than a truncated read of every cable in the database.
- A list page that fails **transiently** (502/503/504, or a dropped connection)
  is now retried twice with a short backoff instead of failing the whole query.
  Paging is where a blip is most expensive: a walk of twenty pages was lost
  entirely if any one of them failed, so the risk grew with the size of the
  result. A 4xx, a rate limit, a decode failure and a cancelled query are not
  retried — those are answers, not blips.
- Unqueryable NetBox endpoints (e.g. action endpoints returning 405, or plugin
  models whose list 500s on pagination) now show a clear message instead of the
  raw API error/exception; the raw detail is logged for operators.
- Topology: each Node Graph node offers a **View in NetBox** link (in the node's
  click menu) to that device's page, browser-rewritten via `PublicURL` like the
  table deep links.
- Object types whose NetBox endpoint returns a bare JSON array instead of the
  paginated `{count,next,results}` envelope (e.g. **Installed Plugins**) now
  parse and return rows, instead of failing with a JSON unmarshal error.
- A query's Branch field accepts a branch **name** or schema id; names resolve
  to the schema id automatically (netbox-branching's header only takes the schema
  id). An unrecognized branch shows a clear message instead of a generic HTTP 400.
  `main` (any case) selects the default branch, and a branch **variable** query
  offers a selectable `main` plus each branch shown as `name (schema id)` to
  disambiguate NetBox's non-unique branch names — degrading to just `main` when
  branching is not installed.
- Topology: logical path edges by default (patch panels and circuits resolve to the far
  device via NetBox cable paths), `connections` query option (`logical`/`physical` — the
  physical view renders panels as nodes), wireless links, and an edge `kind` detail.
- Backend (Go) data source with a provider abstraction (`pkg/provider`) — NetBox REST API
  implemented.
- Dynamic object-type discovery across core and plugin models.
- Joinable, typed table frames with generic flattening of nested NetBox objects.
- Query-driven template variables (`CustomVariableSupport`).
- Change-log annotations (`time/title/text/tags`).
- Deep links from rows to NetBox object pages (survive joins).
- Provisioned Grafana Correlations (Explore drill-downs from Prometheus/Loki series into
  NetBox queries) plus dashboard drill-down links in the demo — see docs/CORRELATIONS.md.
- Browser URL option (`jsonData.publicUrl`): deep links are rewritten to a browser-facing
  NetBox base when Grafana reaches NetBox over an internal address (Docker/k8s DNS).
- v1 and v2 NetBox API token support (auto-detected).
- Configurable join keys (rename + transform: lower/upper/strip-domain/IP-host/interface-short-name/regex),
  multiple per query, plus an automatic host-only `ip` column.
- IP enrichment query type (longest-prefix match via NetBox `prefixes?contains=`).
- Topology query type (devices + cables) for the Node Graph panel, with a connected-only option.
- Config, query, variable and annotation editors.
- Grafana-managed **alerting** support: count-only object queries (**Return count only**)
  emit a single number suitable for alert rules; a sample provisioned alert rule ships in
  `provisioning/alerting/`.
- Alert-table query mode: per-row alert instances with NetBox context as
  labels (one numeric `value` column — constant 1 or a chosen field), plus
  docs/ALERTING.md with label/annotation, "who do I page?", and webhook
  enrichment recipes.
- **Prefix/IP utilization**: opt-in `utilization` (%), `used` and `available` columns for
  `ipam/prefixes` and `ipam/ip-ranges`, computed to match NetBox's own `get_utilization()`
  (containers, pools, `mark_utilized`, utilized child ranges, VRF-scoped).
- Dashboard variables interpolate in the IP-enrichment **IPs** field (e.g. `${flow_ips:csv}`).
- Catalog-ready **enrichment recipes** in the README (Prometheus/SNMP, Loki, flow-by-IP
  exact + longest-prefix) with real screenshots.
- Grafana Cloud readiness: upstream HTTP client built from the Grafana SDK
  (`backend/httpclient`) so Private Data Source Connect (PDC), proxy and TLS settings are
  honored; real (non-placeholder) logo.
- Go + Jest unit tests and Playwright e2e smoke tests.
- `demo/`: one-command demo stack (`demo/run.sh`) — bundled, seeded real NetBox +
  Prometheus + Loki + synthetic telemetry + Grafana with provisioned datasources, dashboard
  and alert rule; bring-your-own-NetBox fast mode; importable dashboard JSON
  (`demo/netbox-demo-dashboard.json`).
- Branch support: a query's optional **Branch** field (a netbox-branching schema id or
  `$variable`) scopes objects/IP enrichment/topology/annotations queries — plus
  branch-scoped dashboard **variable** queries — to that branch via the `X-NetBox-Branch`
  header.
- Filters are now schema-aware: the query editor offers only the fields and operators
  NetBox supports per object type (from its OpenAPI schema), fixing text/other operators
  that previously sent an unsupported lookup the API silently ignored (returning unfiltered
  results). Falls back to the discovered columns when the schema is unavailable.
- Filtering: results larger than the row limit now report how many of the total
  matches are shown, so a truncated table is not mistaken for the full answer.
  Alert queries in table mode fail on a truncated result instead of alerting on
  a subset.
- Filtering: the editor warns when two filter rows resolve to the same NetBox
  parameter (which NetBox ORs) and when a row has a field but no value (which
  NetBox ignores).
- Filtering: new **has any value** operator, the complement of **is empty**.
- IP enrichment now resolves an address to its NetBox record, the interface it
  is assigned to, and the owning device — including whether it is that device's
  primary IP, which is the address SNMP polls. Context fields are namespaced
  (`prefix_*`, `address_*`, `interface_*`, `device_*`); the previous bare names
  are gone. `match_count` reports when an address matched several records, as
  anycast and VRRP VIPs do. **Breaking:** any saved dashboard whose IP-enrichment
  panel still requests the old bare names (`prefix`, `scope`, `tenant`, `role`,
  `vlan`, `description`) will render those columns empty — re-pick context
  fields in the query editor to restore them. The **Join key** source picker for an
  IP-enrichment query now offers those same enrichment columns; it previously offered
  a NetBox object type's fields, none of which the result contains, so every
  suggestion silently produced an empty join key.
- IP enrichment: an IP-enrichment query with no **Limit** set now resolves up to
  1,000 IPs rather than 10,000, matching object queries' default. The prefix
  fallback issues one request per IP that has no address record and cannot be
  batched, so the old default made an unlimited query a multi-minute one. Set
  Limit explicitly to go higher (max 10,000).
- IP enrichment: a batched lookup that fails for part of the IP list now degrades
  only those IPs (their context columns come back blank, and the failure is
  logged) instead of failing the whole query.
- IP enrichment: a degraded query now says so. When the device, address or prefix
  lookup fails — in whole or for part of the IP list — the panel shows a **warning
  notice** naming how many IPs or devices were affected, which column namespace
  (`device_*`, `address_*`/`interface_*`, `prefix_*`) came back blank as a result,
  the HTTP status behind it, and that blank means "the lookup failed", not "NetBox
  has no such data". Previously the blank columns were indistinguishable from an IP
  genuinely having no device or no containing prefix. Degradation and truncation
  notices appear together when both apply.
- IP enrichment: an IP whose address lookup **failed** no longer renders as an IP
  NetBox has never heard of. Such a row previously came back with `match_count 0`
  and a longest-matching prefix — a positive claim that no address record exists,
  on an address NetBox holds — which was indistinguishable from a genuinely
  unregistered IP and worse than a blank row. `match_count` is now empty for those
  rows, the prefix fallback (whose premise is "this IP has no address record") is
  not run for them, and the warning notice names both columns.
- IP enrichment: `interface_name` and `interface_description` are now populated only for
  an address assigned to a **device or VM interface**. NetBox also assigns addresses to
  FHRP/VRRP groups, and those rendered the group's display string
  (`web-vip VRRPv3: 42 (10.0.0.1/24)`) as if it were a switch port. Such rows now leave
  `interface_*` empty, which is what "no interface" means; their `address_*` columns are
  unaffected, because the address record itself is real.
- IP enrichment: when several NetBox records match one IP, the tie-break now prefers a
  record **assigned to an interface**, then one assigned to anything else, then a
  non-deprecated status, then the lowest id. It previously ranked on "assigned to
  something", so an FHRP/VRRP-group record and a device-interface record for the same
  address tied and the row went to whichever NetBox created first — and when that was the
  group record, `interface_*` and `device_*` came back empty with the device-backed record
  sitting unused in the same response.
- IP enrichment: a **join key** whose source column is not in the query's Context fields
  now works. The source is fetched so the key can be derived, and is not added to the
  table — joining on `device_name` while displaying `ip` and `prefix_cidr` previously
  produced an output column that was empty on every row, with nothing to say why.
- IP enrichment: an address batch matching more records than one request can carry is now
  **split and re-read until every record is retrieved**, instead of stopping at the
  10,000-row cap and dropping the remainder unannounced. Losing those records understated
  `match_count` and, worse, made a registered IP look unmatched — which sent the row down
  the containing-prefix fallback and reported it as an address NetBox does not hold. A
  single address with more than 10,000 records of its own cannot be split any further, so
  it is now named in a warning notice instead.
- IP enrichment: a query no longer reports a degradation it recovered from. When one IP is
  given twice in different spellings (`10.20.0.1` and `10.20.0.1/32`) the two can land in
  different batches, and a failure in one is answered by the other; the rows were already
  correct, but the batch tally still counted the address as lost. On a dashboard that was a
  warning about nothing, and for an **alert rule** it rejected an otherwise complete result
  outright.
- IP enrichment: non-canonical IP spellings now resolve. An uppercase, zero-expanded
  or masked IPv6 address (`2001:DB8:85A3::8A2E:370:7334/64`,
  `2001:0db8:85a3:0000:0000:8a2e:0370:7334`) previously came back completely blank —
  the same output as a genuinely unknown host, which the recipes teach you to read as
  external traffic. Addresses are now canonicalised both in the request to NetBox and
  in the result index. This also fixes CIDR input whose mask differs from the stored
  record (`10.20.0.1/32` against a stored `10.20.0.1/24`), which previously resolved
  only when another IP in the same query happened to spell the host NetBox's way.
- IP enrichment: an ambiguous pick is reported even when `match_count` is not among
  the selected columns — an **info notice** states how many rows matched more than one
  address record and that one was picked deterministically.
- Alerting: an ip-enrichment query used by a Grafana alert rule now **fails** when the
  result is truncated or degraded, instead of evaluating on it. Alert
  evaluation converts the frame to numeric-multi and drops `meta.notices` entirely, so
  every truthfulness notice above was invisible to a rule: a rule reducing over
  `match_count` kept evaluating on a partial answer with no error, no notice and healthy
  rule status. Dashboards are unchanged — they still show partial results with the gap
  stated in a notice. Alert evaluation is detected from Grafana's `FromAlert` request
  header, so no query-editor option is involved.
- Errors: a failed request no longer produces a multi-kilobyte error toast. With NetBox
  unreachable, a 400-IP enrichment panel reported a 12,480-character message consisting
  almost entirely of the batched request line repeated twice, with the actual cause
  ("connection refused") at the very end. The request URL is no longer embedded twice,
  and transport failures — not just NetBox HTTP errors — are now trimmed to the cause.
- IP enrichment: a lookup whose columns you did not select is no longer performed. The
  prefix fallback is the expensive one — NetBox's `?contains=` takes a single address, so
  it is one serial request per IP with no address record — and no `prefix_*` column is in
  the default field selection, so a default panel of external/unknown addresses was
  paying for a hop whose every column was then discarded: measured against the demo
  NetBox, **100 unknown IPs went from 100 requests and ~2.0 s to 0 requests and ~0.09 s**,
  and at the 1,000-IP default limit that was ~20 s of pure waste, enough to time the panel
  out. The device hop is skipped the same way when no `device_*` column is selected. A
  skipped lookup also cannot produce a degradation warning — a broken or forbidden
  `dcim/devices` endpoint no longer puts a warning about blank `device_*` columns on a
  result that has no `device_*` column (which on an alerting path was a rule failure).
  Selecting any column of a group restores that group's lookup exactly as before.
- IP enrichment: `is_primary_ip` is always a **boolean** field. It was emitted as a
  string whenever the current IP set resolved no device at all (every address external,
  VM-assigned or unassigned) and as a boolean as soon as one matched, so the same saved
  panel changed field type with the data and boolean value mappings, `filterByValue
isTrue`, field overrides and transformations silently stopped applying on the refresh
  that happened to match nothing. An IP with no device is still null, not `false`.
- `demo/compat-check.sh` covers 4.2 → 4.6 and asserts both IP-enrichment outcomes —
  address → interface → device, and the longest-prefix fallback — so the compatibility
  statement is checked rather than asserted.
- IP enrichment: a new optional context field, `address_assigned_object_type`, exposes
  NetBox's raw `dcim.interface` / `virtualization.vminterface` / `ipam.fhrpgroup` value.
  It is the only way to tell an FHRP/VRRP-assigned address apart from a wholly unassigned
  one — both otherwise leave `interface_*` and `device_*` equally blank. Not selected by
  default.
- IP enrichment: a new context field, `vm_name`, names the virtual machine an address is
  assigned to, so a VM-assigned IP is no longer an unowned row. It is selected by default
  and costs no extra request — NetBox already embeds the nested `virtual_machine` in the
  address record. It is a separate column from `device_name`, not a value merged into it:
  NetBox permits a device and a virtual machine with the same name, so merging would make
  the documented `device_name` → metric `device` join match the wrong host. The two are
  mutually exclusive per row, and `device_*` still correctly stays blank for a VM.
- IP enrichment: `device_is_primary_ip` is renamed **`is_primary_ip`** and now answers for
  **virtual machines** as well as devices. NetBox gives `dcim.device` and
  `virtualization.virtualmachine` the same `primary_ip4`/`primary_ip6` pair, so the flag
  means one thing for both — "is this the address a poller configured from NetBox would
  be pointed at" — and the `device_` prefix was wrong on every VM row. Answering for a VM costs one extra
  batched request and is gated on the column — a query that does not select
  `is_primary_ip` asks NetBox about no virtual machine at all. The bundled demo
  dashboards, `demo/compat-check.sh` and the recipes are updated.
- IP enrichment: `is_primary_ip` is left **blank, never `false`**, for an address assigned
  to an **FHRP/VRRP group**. `ipam.fhrpgroup` has no `primary_*` field of any kind — a
  group _holds_ addresses (`ip_addresses`) and NetBox never elects one of them as primary
  — so `false` would be a confident answer to a question NetBox does not ask. Blank means
  "this kind of owner has no primary-IP concept"; `false` means "this address is not its
  owner's primary", which includes owners that have no primary recorded. A rule or panel looking for
  "registered, and not the management address" should test `is_primary_ip == false`
  rather than "is not true", which also matches every FHRP row and every unresolved IP.
