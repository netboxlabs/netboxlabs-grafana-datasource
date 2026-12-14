# Enrichment recipes

Step-by-step patterns for joining NetBox context onto metrics, logs and flows.

**How enrichment works.** A NetBox query returns a flat table (one row per
device/IP/prefix). A **join key** renames one NetBox field into a column that exactly
matches a label on your metrics or logs (same name, same value), optionally transforming
it on the way (lowercase, strip domain, drop CIDR mask, regex). A Grafana transformation,
usually **Join by field**, then lines the two tables up, and every series row carries its
NetBox context. Full transform reference:
[JOIN-KEYS.md](./JOIN-KEYS.md).

> Want a sandbox with everything pre-wired? See the [Demo](../CONTRIBUTING.md#demo):
> `./demo/run.sh` brings up a real NetBox plus Prometheus, Loki and synthetic telemetry, all
> labeled to match.

## Recipe 1: Enrich Prometheus/SNMP metrics with site, role and tenant

![Prometheus join result](../screenshots/recipes/prometheus-join.png)

**You need:** a Prometheus (or any SQL/TSDB) datasource whose series carry a device
identifier label (here: `instance`), and this plugin connected to your NetBox.

**Steps:**

1. Create a table panel. Query **A** (Prometheus): your metric, e.g.
   `device_cpu_percent`, with **Format = Table** and **Instant** enabled.
2. Add query **B** with the **NetBox** datasource: query type **Objects**, object type
   **Devices** (`dcim/devices`). In **Return fields** pick `name`, `site`, `role`,
   `tenant`, and set **Limit** to cover your fleet (e.g. 1000).
3. Still in query B, add a **Join key**: source `name` → output `instance`, transform
   **strip domain** (`leaf1.dc1.corp` → `leaf1`). The output name must equal your metric
   label exactly.
4. In **Transformations**, add **Join by field**: mode **Outer**, field `instance`.
5. Add **Filter data by values** → keep rows where `Value` **is not null** (drops NetBox
   devices with no metrics), then **Organize fields** and hide `Time`, `name`, and any
   leftover label columns (`__name__`, `job`, …) so only `instance`, `Value`, `site`,
   `role`, `tenant` remain.

**Expected result:**

| instance          | Value | site      | role          | tenant         |
| ----------------- | ----- | --------- | ------------- | -------------- |
| dmi01-akron-rtr01 | 38.2  | DM-Akron  | Router        | Dunder-Mifflin |
| dmi01-albany-sw01 | 21.7  | DM-Albany | Access Switch | Dunder-Mifflin |

**If it doesn't match:** your series may use a different label (`device`, `node`): set
the join key _output_ to that name instead. Case mismatches (`LEAF1` vs `leaf1`) →
transform **lowercase**. All transforms:
[JOIN-KEYS.md](./JOIN-KEYS.md).

## Recipe 2: Enrich Loki logs with device context

![Loki join result](../screenshots/recipes/loki-join.png)

**You need:** a Loki datasource whose streams carry a hostname label (here: `host`).

**Steps:**

1. Create a table panel. Query **A** (Loki): a metric query over your logs, e.g.
   `sum by (host) (count_over_time({job="syslog"}[15m]))`, query type **Instant**.
2. Add query **B** (NetBox): **Objects** → **Devices** (`dcim/devices`); Return fields
   `name`, `site`, `role`, `tenant`; **Limit** e.g. 1000; **Join key** `name` → `host`,
   transform **strip domain**.
3. **Transformations:** add **Labels to fields**, then **Merge series/tables** (Loki
   returns one frame per host, and _merge_ correlates them with the NetBox rows on the
   shared `host` column; don't use _Join by field_ here), then
   **Filter data by values** → keep where the log-count column **is not null**, then
   **Organize fields**: hide `Time` and `name`, and rename the log-count column to
   `Log lines (15m)`. Grafana names that column `Value #A` (after the Loki query's
   refId), so pick whatever it shows in the field dropdown: it will not be plain `Value`
   the way a single Prometheus query is.

**Expected result:**

| Log lines (15m) | host              | site     | role   | tenant         |
| --------------- | ----------------- | -------- | ------ | -------------- |
| 42              | dmi01-akron-rtr01 | DM-Akron | Router | Dunder-Mifflin |

(Column order follows the merge; drag fields in **Organize fields** to taste.)

Now group noisy hosts by site or filter the log volume table to one tenant.

**If it doesn't match:** label named `hostname`/`instance` → change the join key output;
logs carry FQDNs but NetBox has short names → keep **strip domain**; the reverse →
apply a regex transform instead
([JOIN-KEYS.md](./JOIN-KEYS.md)).

## Recipe 3: Enrich flows or logs by IP

Two variants: **exact** (the observed IP exists in NetBox IPAM) and **longest-prefix**
(any IP, resolved to its containing prefix's context). Start with exact; switch when
you see empty joins.

**You need:** any datasource whose rows carry bare IP labels/fields (flow collector,
firewall or DNS logs, …) and this plugin connected to your NetBox.

**3a: exact IP join**

![Exact IP join result](../screenshots/recipes/flow-ip-exact.png)

1. Query **A** (your flow datasource): a table of flows keyed by IP, e.g. Prometheus
   `topk(15, rate(flow_bytes_total[5m]) * 8)` with labels `src_ip`, `dst_ip`, with
   **Format = Table** and **Instant** enabled.
2. Query **B** (NetBox): **Objects** → **Ip Addresses** (`ipam/ip-addresses`); Return
   fields `address`, `tenant`, `description`; **Limit** e.g. 1000; **Join key**
   `address` → `src_ip`, transform **IP host** (drops the `/24` mask so
   `10.112.128.1/24` matches the label `10.112.128.1`).
3. **Transformations:** **Join by field** (Outer) on `src_ip`, then
   **Filter data by values** → `Value` **is not null**, then **Organize fields**: hide
   `Time`, `address`, `ip`, `job`, `instance`, rename `Value` → `bps`.

**Expected result:**

| src_ip        | dst_ip      | bps        | tenant         | description  |
| ------------- | ----------- | ---------- | -------------- | ------------ |
| 10.112.128.1  | 10.113.1.7  | 48,200,113 | Dunder-Mifflin | rtr01 uplink |
| 10.112.129.10 | 203.0.113.7 | 9,881,220  | Dunder-Mifflin |              |

**3b: IP enrichment (works for any IP)**

Exact joins fail for IPs that aren't individually registered in IPAM. The
**IP enrichment** query type resolves each IP to whatever NetBox does know about
it — the address record, its interface and owning device, or failing that the
longest containing prefix:

1. Create a dashboard variable `flow_ips` (type **Query**, your flow datasource), e.g.
   Prometheus `label_values(flow_bytes_total, dst_ip)`. Enable **Multi-value** +
   **Include All**.
2. Add a NetBox query: query type **IP enrichment**; in **IPs** enter
   `${flow_ips:csv}`; pick context fields. Which columns come back populated for a given
   IP depends on what NetBox actually knows about that address — per row, it's always
   exactly one of three outcomes, never a mix:
   - **The IP is a registered address assigned to a device interface** (e.g. a loopback
     or a routed interface): `address_*` (`address_dns_name`, …), `interface_name`,
     `is_primary_ip` and `device_*` (`device_name`, `device_site`, `device_manufacturer`, …) populate.
     `address_id` and `device_id` carry the address record's and the device's NetBox id. `prefix_*` stays blank — the device hop already answered the question a prefix
     lookup would.
   - **The IP is a registered address not assigned to any interface, or assigned to a VM
     interface** (VMs have no NetBox device): `address_*` populates (plus `interface_name`
     and `vm_*` for the VM case), but `device_*` stays blank — there's no device to
     attach — and `prefix_*` still stays blank; a matched address record never falls
     through to the prefix lookup. The virtual machine itself **is** named, in `vm_name`,
     which is in the default field selection for exactly that reason: without it a
     VM-assigned row would have no owner column at all. It is a column of its own rather
     than a value folded into `device_name` on purpose — NetBox lets a device and a
     virtual machine share a name, so folding the two together would make the
     `device_name` → metric `device` join in step 4 match the wrong host. `vm_name` and
     `device_name` are mutually exclusive per row. The other `vm_*` column is `vm_id`, the
     VM's NetBox id (free, like the name). A VM's cluster, site, role, platform and status are not offered: each
     would cost a second NetBox request, whereas the name and id are already inside the
     address record and so are free.
     `is_primary_ip` is the one VM fact worth that second request, and it is not a
     `vm_*` column because it is not a VM-only fact: NetBox gives a virtual machine
     `primary_ip4`/`primary_ip6` exactly as it gives a device them, so the flag answers
     on a VM row as readily as on a device row.
     NetBox also lets an address be assigned to something that is not an
     interface at all — an **FHRP/VRRP group**, say — and `interface_*` stays blank for
     those: there is no interface to name. `address_*` still populates, because the
     address record itself is real. That leaves an FHRP-assigned address and a wholly
     unassigned one looking identical (`interface_*` and `device_*` both blank on
     either) — add `address_assigned_object_type` to tell them apart: it carries
     NetBox's raw relation string (`dcim.interface`, `virtualization.vminterface`,
     `ipam.fhrpgroup`), blank meaning unassigned. Read that blank **only against a row
     that matched an address record** — a row in the third outcome below matched none,
     so every `address_*` column is blank there too, this one included. `address_status`
     is the discriminator: populated ⇒ a record matched ⇒ blank really does mean
     "assigned to nothing". See `address_assigned_object_type` below for why this is the
     only signal that finds a VRRP/HSRP virtual address — `match_count` does not.
   - **The IP matches no address record at all**: only then does the query fall back to
     the longest-**containing** prefix, populating `prefix_cidr`, `prefix_scope`,
     `prefix_tenant`, `prefix_role`, `prefix_vlan`, plus `prefix_id` (the
     prefix's NetBox id) and `prefix_scope_type` (what kind of object
     `prefix_scope` names: `dcim.site`, `dcim.region`, `dcim.location`, …).
     `address_*`/`interface_*`/`device_*` stay blank. There is no `prefix_site`: NetBox 4.2 replaced a prefix's `site` with a
     generic **scope** (a site, a region or a location), surfaced here as `prefix_scope`
     — it carries the site name for a site-scoped prefix. That replacement is also why
     4.2 is the supported floor; see [Requirements](../README.md#requirements).

   **Selecting fields is also a performance choice.** Each group of columns costs the
   lookup that fills it, and a group you don't select is not looked up. That matters most
   for `prefix_*`: NetBox's `?contains=` takes one address at a time, so the fallback is
   one lookup per IP with no address record and cannot be batched. Eight run at once,
   which shortens the wait but not the work: a 1,000-IP panel of external addresses is
   1,000 requests; at ~0.35 s each against a large remote NetBox, that is still around 45 s.
   A value that is not an address is not looked up. The default field
   selection contains no `prefix_*` column and therefore makes no prefix request at all;
   add one only when you want prefix context. `prefix_id` and
   `prefix_scope_type` cost nothing beyond that fallback. `device_*` columns other
   than `device_id` cost one extra batched request for the whole IP list;
   `device_manufacturer` comes from the device's type in that same request. `address_id`,
   `device_id`, `vm_id` and `vm_name` cost nothing: they come from the address
   record. To link a row back to NetBox, use a data link to
   `<NetBox URL>/dcim/devices/<id>/`, or read more about the object with an `objects`
   query filtered on `id`. `is_primary_ip` costs up to two: the same device request (shared
   if you selected `device_*` anyway) plus a batched virtual-machine request, because a
   VM's primary address — unlike its name — is not carried inside the address record.
   Both are gated on the column: a query that doesn't select it asks NetBox about no
   virtual machine at all. These are NetBox mode's costs; replica-cache mode's differ
   per column (see [REPLICA-CACHE.md](REPLICA-CACHE.md#ip-enrichment)).

3. The result is a table keyed by `ip`. Use it standalone, or **Join by field** on `ip`
   against your flow table (rename the flow label to `ip` with an _organize fields_
   transform, or set a join key output accordingly).
4. To carry the flow through to the **device's own metrics**, add a second target on the
   same panel (set the panel datasource to **-- Mixed --**) and join on the device name.
   The enrichment's `device_name` is NetBox's device name, and that is what
   device/interface metrics are labelled with:

   - Add a Prometheus target, e.g. `device_cpu_percent` (format **Table**, **Instant**).
     In the bundled demo it carries `device="AMS1-leaf-01"`, and so do `device_up`,
     `interface_oper_up` and `interface_in_octets_total`.
   - On the NetBox target, add a **Join key**: source `device_name`, output `device`
     (transform **none**). That renames the column to match the metric's label.
   - Add a **Join by field** transform on `device`, mode **outer**.

   Verified against the bundled demo: all 10 `flow_bytes_total` `src_ip` values resolve to
   a `device_name` that is present in Prometheus's `device` label — a 10/10 join.

   **Your exporter may not label by NetBox's device name.** A real SNMP exporter typically
   labels by `sysName`, an FQDN, or the polled management address, and none of those has to
   equal the NetBox name. Check first with `label_values(<your metric>, device)` (or
   `instance`). If the values differ only in form, bridge them with a join-key transform
   rather than renaming anything in NetBox: **lowercase** for case differences, **strip
   domain** for `leaf01.dc.example.com` → `leaf01`, or **regex** for anything else — see
   [JOIN-KEYS.md](./JOIN-KEYS.md). If your exporter labels by management IP instead, join
   on `ip` (see the note on `is_primary_ip` below).

**Expected result** (real `ds/query` response against the bundled demo NetBox, contrasting
all three outcomes):

| ip          | address_dns_name   | device_name  | vm_name    | is_primary_ip | interface_name | prefix_cidr   | prefix_scope | prefix_tenant | prefix_role | prefix_vlan    |
| ----------- | ------------------ | ------------ | ---------- | ------------- | -------------- | ------------- | ------------ | ------------- | ----------- | -------------- |
| 10.20.0.1   | leaf01.example.net | AMS1-leaf-01 |            | true          | Ethernet1      |               |              |               |             |                |
| 10.40.0.5   |                    |              | demo-vm-01 | true          | eth0           |               |              |               |             |                |
| 10.10.10.50 |                    |              |            |               |                | 10.10.10.0/24 | AMS1         | Grafana Demo  | LAN         | ams1-lan (110) |

`10.20.0.1` is AMS1-leaf-01's primary IP on `Ethernet1` — a registered, interface-assigned
address, so `address_*`/`interface_*`/`device_*` populate and `prefix_*` stays blank;
`vm_name` is blank because a device is not a virtual machine. `10.40.0.5` is a VM's `eth0`
— a registered address with no owning NetBox device, so `interface_name` and `vm_name`
populate but `device_*` (and `prefix_*`) don't. The two name columns are exactly the
contrast: each row is named, and which column names it tells you which model NetBox holds
it in. `is_primary_ip` is `true` on **both** of those rows, which is why it carries no
`device_` prefix: 10.40.0.5 is `demo-vm-01`'s `primary_ip4` in NetBox in precisely the
sense that 10.20.0.1 is AMS1-leaf-01's. `10.10.10.50` has no address record at all, so
the query falls back to the containing prefix (`10.10.10.0/24`) and every
address/device/interface column is blank — `is_primary_ip` included, since a row that
found no owner has nothing to be the primary address of.
An IP matching neither an address record nor a containing prefix comes back with every
context column blank — signal too (unknown/external traffic).

**Three signals worth knowing about:**

- **`is_primary_ip`** — whether this address is the primary IP of whatever owns it: the
  one NetBox designates as that host's management address, and therefore the one an SNMP
  poller configured from NetBox would be pointed at. It tells you _which_ of a host's
  several addresses this row is, which matters when a host appears more than once in a
  flow table.

  It answers for **devices and virtual machines alike**, and that is why it carries no
  namespace: NetBox gives `dcim.device` and `virtualization.virtualmachine` the same
  `primary_ip4`/`primary_ip6` pair, so a `device_` prefix would be a lie on every VM row.

  **Blank does not mean "not primary."** `false` means this address is not its owner's
  primary — which includes the common case of an owner NetBox holds no primary for at all
  (3 of the 15 devices in the bundled demo are in exactly that state). Blank means the
  question does not apply to this row, and
  there are three ways to get one: the IP matched no address record (the prefix-fallback
  outcome — no owner was ever reached); the address is assigned to nothing; or the address
  is assigned to an **FHRP/VRRP group**. That last one is the case worth knowing, because
  it is blank for a reason the other columns don't share: NetBox has no primary-IP concept
  for FHRP groups _at all_. An `ipam.fhrpgroup` **holds** addresses — `ip_addresses` is a
  list — and never elects one of them as primary; the model has no `primary_*` field of
  any kind (verified against NetBox 4.4.10's schema). So the column is left empty there
  rather than answering `false` to a question NetBox never asks. Filter accordingly: to
  find "registered, and not the management address", the test is `is_primary_ip == false`
  — `is not true` sweeps in every FHRP row and every unresolved IP alongside it.

  The whole value space, from one query against the bundled demo NetBox:

  | ip          | owner                     | address_assigned_object_type | is_primary_ip |
  | ----------- | ------------------------- | ---------------------------- | ------------- |
  | 10.20.0.1   | AMS1-leaf-01 (device)     | dcim.interface               | true          |
  | 10.40.0.5   | demo-vm-01 (VM)           | virtualization.vminterface   | true          |
  | 10.40.0.6   | demo-vm-01 (VM)           | virtualization.vminterface   | false         |
  | 10.50.0.1   | demo-vrrp-42 (FHRP group) | ipam.fhrpgroup               |               |
  | 10.10.10.50 | none — prefix fallback    |                              |               |

  The last two rows are the ones to read carefully: both are blank, and neither blank is a
  failed lookup. `10.50.0.1` resolved perfectly — NetBox simply has no primary IP to report
  for a VRRP group — while `10.10.10.50` never found an owner to ask. If a genuine failure
  had blanked the column, the frame would carry a warning notice saying so; blank on its own
  is never evidence of one.

  It is **not** itself a join key, and the useful join does not go through it. Whether you
  can join on the IP at all depends on your exporter: only if it labels series with the
  polled address (`instance="10.20.0.1"` or similar) is there anything for `ip` to match.
  The bundled demo's exporter does not — no metric on any device or interface carries an
  IP-shaped value on `device`, `instance`, `interface` or `job` — so on this stack the
  device-name join in step 4 is the one that works. Check your own with
  `label_values(<your metric>, instance)` before designing around either.

- **`match_count`** — how many NetBox address records matched the IP, before the row you
  see was picked. `1` is the normal case. `> 1` means NetBox genuinely holds several
  address records for that host — an anycast address registered once per device, or a
  virtual IP recorded separately on each member interface; the plugin picks one match
  deterministically so the row is stable across queries, but a count above 1 is your cue
  that "the device" isn't unique for that address. On such a row `address_id`,
  `device_id` and `vm_id` come from the picked record, like every other address column.

  It is **not** a VRRP/HSRP detector. When a virtual address is modelled the way modern
  NetBox intends — one address record assigned to an **FHRP group**, with the redundant
  interfaces as members of that group — there is only ever one record, so `match_count` is
  `1` and nothing here distinguishes it. Use `address_assigned_object_type` for that; see
  below.

  The pick, in order: a record **assigned to an interface** (device or VM) wins, then one
  assigned to **anything else** (an FHRP/VRRP group, say), then a **non-deprecated**
  status, then the **lowest NetBox id**. Interface assignment comes first because it is
  the only kind that can fill `interface_*` and `device_*` at all — a VRRP group record
  can describe the address but can never name a port or a device, so preferring it would
  hand you a blank row while the answer sat in the other record. Assignment outranks
  status for the same reason: a deprecated interface record still names the device, and
  `address_status` shows you it's deprecated.

- **`address_assigned_object_type`** — what the address record is assigned to, as
  NetBox's own raw relation string: `dcim.interface`, `virtualization.vminterface`, or
  `ipam.fhrpgroup`. Blank means unassigned — but blank is not _self_-evidence of that, and
  the difference matters when you build an alert on it. Three different situations all
  leave it empty: an address record that really is assigned to nothing; an IP that matched
  no address record at all, which never reaches this column; and an IP whose address lookup
  partially failed, which degrades and raises a WARNING notice on the frame. Only the first
  is "NetBox says nothing owns this". Pair it with `address_status` — populated ⇒ a record
  matched — and heed the frame notices, which for a degraded query say exactly which
  columns are blank for a reason the data cannot show. This column, **not** `match_count`,
  is the signal for a **VRRP/HSRP virtual address**. The two look like they should overlap
  and don't: a virtual address is shared across a redundant pair much as an anycast address
  is shared across several devices, but NetBox models it as a single address record
  assigned to an FHRP group — the redundant interfaces are members of the _group_, not
  separate address records — so `match_count` is **1**, exactly like an ordinary address.
  (Verified: an FHRP-assigned address returns `match_count = 1`.) `match_count` rises only
  when NetBox genuinely holds several address records for the same host, which is the
  anycast/duplicate case. Meanwhile the FHRP row leaves `interface_*` and `device_*` blank —
  there is no port or device to name a virtual-group address with — so on its own it looks
  exactly like an address NetBox has no record of. `address_assigned_object_type` reading
  `ipam.fhrpgroup` is the only thing that tells those apart; an alert or dashboard that
  keys on `match_count > 1` to find virtual addresses will miss every one of them.
  It's offered rather than defaulted: most rows are blank or `dcim.interface`, so it
  earns a column only when the VRRP/HSRP case is actually in play.

**If it doesn't match:** exact join (3a) returning mostly empty context → your observed
IPs aren't individually registered in IPAM; switch to 3b. Longest-prefix rows all empty →
the containing prefixes aren't in NetBox, or the variable is empty (check its
`label_values(...)` query returns IPs). Mask/format mismatches → see the transform
reference in
[JOIN-KEYS.md](./JOIN-KEYS.md).

> **In an alert rule** there is no variable to feed the IPs in. Use the query's
> **NetBox scope** source instead — every address under a prefix, VRF or tenant —
> and join the metric's IP against it in a SQL expression:
> [Alerts on IP-only metrics](alerting/ip-only-metrics.md).

## Prefix & IP utilization

Prefixes and IP ranges expose three extra columns: `utilization` (percent used, 0 to
100), `used`, and `available`. The backend computes them to match the figure shown in
NetBox's own UI (network/broadcast excluded for IPv4 non-pool prefixes, container
prefixes measured by child-prefix coverage, `mark_utilized` ⇒ 100%).

They are opt-in: they appear only when you add them to **Return fields**, so ordinary
IPAM queries pay no extra cost.

![Prefix utilization](../screenshots/recipes/prefix-utilization.png)

**Steps:**

1. Add a panel with query type **Objects**, object type **Prefixes** (`ipam/prefixes`) or
   **Ip Addresses → IP ranges** (`ipam/ip-ranges`). Add filters as usual (e.g. `site`,
   `tenant`, `role`).
2. In **Return fields**, pick `prefix` (or `start_address`) plus `utilization`, `used`,
   `available`.
3. Visualize: a **Gauge** or **Bar gauge** on `utilization` with thresholds (e.g. green < 75,
   red ≥ 90) shows capacity per subnet. A **Table** with all three columns gives the raw
   numbers, sorted by `utilization` to surface the fullest subnets.

**Expected result** (Table):

| prefix        | utilization | used | available |
| ------------- | ----------- | ---- | --------- |
| 10.10.10.0/24 | 1           | 3    | 251       |
| 10.20.20.0/24 | 0           | 2    | 252       |

**Notes:** utilization is scoped to the object's VRF and mirrors NetBox's own figure. A
leaf prefix's `used` is the de-duplicated set of its child IP addresses plus any
marked-utilized child ranges, a container prefix is measured by child-prefix coverage,
and an IP range by its child-IP count. It's computed only when a utilization field is
requested (a few extra NetBox calls per row), so ordinary IPAM queries are unaffected.

## Joining in a SQL expression

The recipes above join in the browser, with a panel transformation. A Grafana
**SQL expression** runs the same join on the server instead, which is what you
want when nothing is going to run a transformation: a backend that posts a
dashboard's queries to `/api/ds/query`, or an alert rule (that case has a page of
its own, [NetBox context on metric alerts](alerting/rule-time-join.md), which also
covers the `sqlExpressions` feature toggle and the dialect).

Three queries, with the two inputs hidden so the panel draws only the join:

- **CPU**: Prometheus, `Instant`, format **Table**, e.g. `device_cpu_percent`
- **NB**: NetBox **Objects**, _Devices_, return fields `name, site_slug, role_slug`
- **J**: **Expression → SQL**:

  ```sql
  SELECT NB.site_slug AS site, COUNT(*) AS devices
  FROM CPU JOIN NB ON CPU.device = NB.name
  GROUP BY NB.site_slug
  ```

**Join on keys that survive a rename.** `site_slug` against a `site` label, `id`
against a `netbox_id` label. A display name is the one thing in NetBox people
edit freely, and a join on it breaks the day someone tidies a site's name. A
[join key](./JOIN-KEYS.md) renders numbers as plain strings (`42`, never `42.0`), so
`id` lines up with a Prometheus label as it is.

**The NetBox side has to be complete, or the panel fails.** An ordinary NetBox
query that matches more objects than its **Limit** returns what fits and says so
in a notice (_Showing 100 of 5,000 matching objects_). An expression drops that
notice, so the same result used to reach the panel as a confident wrong number: a
join at limit 5 over 15 devices reported `AMS1: 5`, with nothing to say ten were
missing. A NetBox query that feeds an expression now fails instead:

```
Query feeding an expression returned 5 of 15 matching objects, so it would
compute on an incomplete result. Raise the row limit (max 10,000) or add
filters so every match fits.
```

- With the inputs hidden, the panel shows only the expression's own error
  (`could not run sql expression [J] because it selects from the results of query
[NB] which has an error`). Unhide **NB**, or open the query inspector, to read
  the message above.
- The same applies when part of the result could not be measured or a lookup
  failed: anything a plain query would have stated in a notice.
- Grafana marks these queries with the `X-Grafana-From-Expr: true` request header,
  and the browser sends it for the whole panel as soon as it contains any
  expression. So a NetBox table drawn directly in such a panel is held to the same
  standard even if no expression reads it, and a panel with more matches than its
  Limit fails where it used to show a page with a notice: raise the Limit, or move
  the table to a panel of its own. A backend calling `/api/ds/query` itself should
  send the header too; without it the NetBox query is treated as an ordinary
  dashboard query and a truncated result goes through.
- The ceiling is 10,000 rows, so an inventory larger than that cannot be joined
  whole. Filter the NetBox query down to what the panel is about, and aggregate in
  PromQL before the join where you can: Grafana's own `sql_expression_cell_limit`
  (100,000 input cells) is usually reached first.

**Read only the objects the panel shows.** When the metrics carry each object's
NetBox id (a `netbox_id` label), filter the NetBox query by those ids instead of
reading every object:

- a hidden dashboard variable of the metric's ids, from the same selector as the
  panel's query, e.g. Prometheus `label_values(device_cpu_percent{site=~"$site"}, netbox_id)`:
  multi-value, **Include All** on and selected, and no **Custom all value**, so
  All sends every id the variable lists (with the custom value `$__all` the
  filter is dropped and every object is read);
- on **NB**, the filter `id` = `${netbox_ids}`.

The NetBox side then grows with what the panel shows, not with the inventory, and
narrows when the dashboard's filters do. A list too long for one request is read
in batches, each id once, the total exact. Keep in mind:

- an empty variable sends no filter, so the query reads every object again;
- more than 10,000 ids is refused, naming the count: no query shows more objects
  than the ceiling above, and each batch is a request;
- a sorted query read in batches is sorted within each batch (a notice says so):
  sort in the panel if the order matters.

**A reference's own fields.** A NetBox row carries each reference (`site`,
`device_type`) in a short form, and a column named `<ref>__<col>` reads a field of
it: `device_type__manufacturer` is a device's manufacturer, `device_type__model`
its model. In NetBox mode they come with the row, so they cost no extra request;
replica-cache mode reads the referenced rows once for every reference named. Add
them to **Return fields** (in NetBox mode the list offers the references nested
in references; type any other), and use them in SQL as they are:
`NB.device_type__manufacturer`. The short
form carries only some fields (a site's has no region), so a column that can't
exist, or a misspelled reference, comes back empty with a warning naming it, and
an alert rule or SQL expression reading it fails with that warning.

## Links and their interfaces

A **Topology edges** query returns one row per link and direction. Besides
`device`, `peer`, their roles, sites and ids, and `link_kind`, each row names the
interface at each end:

| device | device_interface | device_interface_id | peer   | peer_interface | peer_interface_id | link_kind |
| ------ | ---------------- | ------------------- | ------ | -------------- | ----------------- | --------- |
| leaf1  | Ethernet1        | 101                 | spine1 | Ethernet49     | 205               | path      |
| leaf1  | Ethernet2        | 102                 | spine1 | Ethernet50     | 206               | path      |
| spine1 | Ethernet49       | 205                 | leaf1  | Ethernet1      | 101               | path      |
| spine1 | Ethernet50       | 206                 | leaf1  | Ethernet2      | 102               | path      |

- **Parallel links differ only in their interfaces.** Join a link to its
  traffic on device and interface, from either end.
- **The names are NetBox's own** (`GigabitEthernet0/1`, not `Gi0/1`). If your
  metrics use another form, normalize one side to match.
- **Cable paths and wireless links carry them.** A path through patch panels or a
  circuit names the interfaces at its two ends. With **Connections: physical**,
  cable rows leave the four columns empty, because a cable can end on a
  patch-panel port; wireless rows still carry them.
- **A link appears once from each side** when both its devices match the
  **Device filter**, and once when only one does. To list each link once, keep
  one row of each pair in a [SQL expression](#joining-in-a-sql-expression), with
  the Topology edges query as `B`:

  ```sql
  SELECT b.device, b.device_interface, b.peer, b.peer_interface, b.link_kind
  FROM (SELECT * FROM B WHERE device_interface_id <> '') b
  LEFT JOIN (SELECT * FROM B WHERE device_interface_id <> '') r
    ON r.device_interface_id = b.peer_interface_id
   AND r.peer_interface_id = b.device_interface_id
  WHERE r.device IS NULL OR b.device_interface_id < b.peer_interface_id
  ```

  It lists cable paths and wireless links. Cable rows (physical mode) have no
  interface ids, so the `<> ''` filters drop them before the join, which would
  otherwise pair every cable row with every other. The `LEFT JOIN` keeps a link
  to a device outside the filter, which has only one row. The ids are text, so `<`
  compares them as text; it still keeps exactly one row of each pair.

## Beyond joins

- **Dashboard variables:** variable type **Query** → NetBox datasource → object type
  (e.g. _Sites_), value field `slug`, text field `name`. Chain them
  (`devices` filtered by `site=$site`) and reference as `$site` in any panel.
  A multi-value selection becomes an OR filter, and so does **All**: every option
  of the variable, as one repeated NetBox parameter each. On a few hundred sites
  that is a very long URL and a slow query to say "no filter". When the variable
  really does list everything, set its **Custom all value** to `$__all`: the data
  source drops a filter row whose value is exactly that token, so All sends no
  filter at all. It is opt-in because All is not always everything — for a chained
  variable (`sites in $region`) or a hand-written list it means every option _on
  offer_, and dropping the filter would widen the panel to the whole inventory. A
  caller with no variables to expand, such as a backend posting to
  `/api/ds/query`, sends `$__all` as the filter value for the same effect.
  On an IP-enrichment query's IP list the token has nothing to drop — the list is
  the input — so All resolves nothing, like an empty list.
- **Change annotations:** add a dashboard annotation backed by NetBox; optionally
  restrict to content types (`dcim.device`, `ipam.prefix`) or follow one object and the
  changes recorded against it. Each marker says what changed. See
  [Device dashboard with change markers](#device-dashboard-with-change-markers), and
  [Push recipe, no plugin](#push-recipe-no-plugin) for markers stored in Grafana.
- **Deep links:** include the `display_url` column (hideable); the primary label column
  links each row back to its NetBox object page, and links survive joins.

## Device dashboard with change markers

An annotation can follow one device: its own changes, the changes NetBox records
against it (its interfaces, and cables being connected to them), and the changes to
what's attached to it. Each marker says what changed.

1. Add a dashboard variable of type **Query** → NetBox datasource → _Devices_, value
   field `name`, called `device`.
2. Add an annotation (dashboard settings → Annotations) backed by NetBox, and set:
   - **Scope type:** `dcim.device`
   - **Scope:** `$device`
   - **Match by:** Name

   Several names, or a multi-value variable, put every matching device in scope.
   Device and virtual machine names match case-insensitively; other types match
   exactly. If one name matches more than 20 objects, the query fails: give the
   variable ids and set **Match by** to ID. A scope of more than 100 objects fails
   too: narrow the variable's selection, or give its All option the custom value
   `$__all`. To type a name that contains a comma, write it as `\,`; variable values
   are escaped for you.

   All with the custom value `$__all` follows every object of the Scope type in
   NetBox, not only the variable's options: a device variable chained to one site
   follows every site's devices. The track is the type's own changes and the
   changes recorded against those objects, such as their interfaces'. With
   Include descendants on, it also has IP and MAC addresses on that kind of
   interface and services whose parent is of that type, and for devices every
   cable and module (a cable between two circuits too: a cable's change doesn't
   say what it connects). These are read by type, so the cost doesn't grow with
   how many objects there are, and the token needs to read NetBox's object
   types. To see every change in NetBox, leave Scope empty.

   Scope type, Actions and Changed fields take dashboard variables. A variable with
   no value, or All with the custom value `$__all`, leaves Actions or Changed fields
   unfiltered; Scope type needs exactly one value.
3. A marker reads like `Ethernet2 on NYC1-leaf-01`, then one `field: before → after`
   line per changed field (at most 5, then `+N more`), the change message if there is
   one, and `Updated by <user> · Open in NetBox`. Related objects show by name
   (`role: Leaf → Spine`).

Cut the noise with the other editor fields:

- **Actions:** only created, updated or deleted changes. Empty means all. Two
  Actions are read exactly, one read each, so they cost twice the reads.
- **Changed fields:** only updates that touch these top-level fields (`status`, `role`).
  Write a custom field as `cf_<name>`. Matching fields are listed first. Creates and
  deletes are governed by Actions alone. This filter scans up to 2,500 change rows
  per read; if the range holds more, a last marker says older changes weren't checked.
  Custom fields are checked against NetBox's list. A token that sees only some custom
  fields gets the others refused, and a field created in the last minute may be refused
  briefly. A deleted custom field's history can only be filtered with `custom_fields`.
- **Journal entries:** also show journal entries (for the scoped objects when a
  scope is set), tagged `journal`. The token needs permission to read them
  (`extras.view_journalentry`). If they can't be read, or NetBox takes too long
  to return them, the change markers still show, and a warning marker at the
  end of the range says why.

**Include descendants** is on by default when a scope is set. It adds what NetBox
doesn't record against the device: its cables (edits and deletions too), IP and MAC
addresses on its interfaces (including ones removed or moved off), modules and
services. A virtual machine gets its addresses and services; an interface, its cable
and its addresses. A cable shows all its changes in the range, including from before
it reached this device or after it left. A cable deleted from, or moved off, a console,
power, front or rear port doesn't show. When Limit leaves changes out, a marker at the
start of the range says so.

What's attached is found from NetBox's indexes: interfaces, cables, modules,
services and MAC addresses from their lists, IP addresses from the changes
recorded against the interfaces, then the changes to each by id. So it doesn't
depend on how big the change log is. On a small device it costs ten more
NetBox requests per refresh (eleven with Match by ID), plus one for each kind
attached to it: cables, IP addresses, MAC addresses, modules and services. Add a
request per two hundred or so interfaces for the MAC list, the IP history and
the cable ends, and per two hundred or so attached objects of one kind. The IP
history can take up to five requests per two hundred interfaces when those
interfaces have a long history of IP changes: it reads each batch's history
newest first, up to 2,500 rows, with no start date. In a test on a NetBox
with 3 million change-log rows, a device's refresh took about 0.8 seconds with
the switch on over 1 hour, 1.2 seconds over 24 hours and 2 seconds over 7 days,
against about 0.15 seconds with it off.

Something taken off the device or deleted leaves nothing to list. An IP address
is still found from its history on the interfaces, while NetBox keeps that
history. A MAC address, module or service, or an IP address whose history is
gone, is looked for in one page of the change log: 500 rows of address changes
and 500 of module and service changes. One removed within the page's reach also
shows its earlier changes in the range, for at most a request more per kind. In
the same test, the page reached back about 17 minutes for addresses and about
2.4 hours for modules and services. When a page doesn't reach the start of the
range, a marker at the end of the range says so: "Removals before `<time>` not
checked: …". That's normal on a busy NetBox. "Removals not checked: …" means
the page couldn't be read, in time or at all. A slow NetBox is the usual
cause; if the datasource's Timeout is under 16 seconds, raising it gives the
page more time.

Listing needs the token to have view permission on MAC addresses, modules and
services (`dcim.view_macaddress`, `dcim.view_module`, `ipam.view_service`).
Without one, that kind comes only from the one-page look, and on a busy NetBox
the marker says older changes to what's attached weren't checked. Object
permissions that hide some objects from the token do so silently, and those
objects' changes come only from that page.

If the reads fail, or take longer than 8 seconds (or half the datasource's
Timeout, if that's shorter), the rest of the track still shows, with a warning
marker. The cost grows with the scope, so turn Include descendants off on an
annotation whose scope is very large, such as hundreds of devices. With it off, a deleted cable
shows at most as an interface update with no changed fields: NetBox records the
deletion against the cable, not the device.

For an interface dashboard, names like `Gi0/1` repeat on every device. Set
**Scope type** to `dcim.interface`, give the variable the value field `id` (text field
`name`) and set **Match by** to ID. IDs are not checked against NetBox, so a deleted
object's history still shows. Markers name the interface with its device, as in
`on Gi0/1 (leaf1)`.

Not included: the devices inside a site, location or rack scope, the members of a
virtual chassis, and (on NetBox 4.2) rack reservations against a rack.

A bad scope shows up as a **NetBox annotation error** marker at the right edge of the
time range, and as the error in the annotation editor, since dashboards don't show
annotation errors themselves. That covers an unknown name, an unknown type, an empty
variable, and a variable set to **All** with no **Custom all value** when All covers more
than 100 objects. Below that, All scopes to every object it covers. `$__all` scopes to
every object of the Scope type, and only an empty Scope means "no scope".

## Push recipe, no plugin

If you want markers stored in Grafana, with their own edit and delete, have NetBox push
them. This needs no plugin: a NetBox Event Rule runs a Webhook that posts to Grafana's
annotations API.

1. In Grafana, create a service account with the Editor role (it needs
   `annotations:create`) and a token for it.
2. In NetBox, create a **Webhook**:
   - **Payload URL:** `https://<grafana>/api/annotations`. NetBox's background worker
     makes the call, so that URL must be reachable from it.
   - **HTTP method:** POST; **HTTP content type:** `application/json`
   - **Additional headers:** `Authorization: Bearer <service-account token>`
   - **Body template:** the Jinja below.
3. Create an **Event Rule** for the object types you care about (for example
   `dcim.device`), on object created, updated and deleted, with action Webhook pointing
   at the one above.

```jinja
{%- macro show(x) -%}{{ "—" if x is none or x == "" else x }}{%- endmacro -%}
{%- set pre = snapshots.prechange or {} -%}
{%- set post = snapshots.postchange or {} -%}
{%- set ns = namespace(lines=[]) -%}
{%- if pre and post -%}
  {%- for k, v in post | dictsort -%}
    {%- if k not in ["created", "last_updated"] and show(pre.get(k)) != show(v) -%}
      {%- set ns.lines = ns.lines + [(k | e) ~ ": " ~ (show(pre.get(k)) | e) ~ " → " ~ (show(v) | e)] -%}
    {%- endif -%}
  {%- endfor -%}
{%- endif -%}
{"tags": ["netbox", {{ data.name | default(data.display, true) | string | tojson }}], "text": {{ ("<b>" ~ (data.display | e) ~ "</b> " ~ (event | e) ~ " by " ~ (username | e) ~ ("<br>" if ns.lines else "") ~ ns.lines | join("<br>")) | tojson }}}
```

Every NetBox value goes through `e` (HTML-escape), and the whole text through `tojson`
(JSON-quote), because Grafana renders annotation text as HTML. The body has no `time`,
so Grafana stamps the arrival time. The `pre and post` check keeps creates and deletes
to a single line. Each create, update and delete makes one annotation, tagged `netbox`
and the object's name. NetBox's webhook sandbox supports `e`, `tojson` and `dictsort`
(checked on 4.4).

On a dashboard, add an annotation using the built-in **Annotations & Alerts** query,
filtered by tag `netbox` (add the object's name as a second tag to follow one object).

Trade-offs against the datasource's own markers:

- The service-account token is stored in NetBox.
- There is no backfill: only changes made after the rule exists appear.
- Related objects show as ids (`role: 2 → 1`), because webhook snapshots hold ids.
- NetBox's background worker must be running for webhooks to fire.

On NetBox 4.4 and later, a change message set through the `changelog_message` field of a
REST write's body is recorded with the change and shown by the datasource's markers.

