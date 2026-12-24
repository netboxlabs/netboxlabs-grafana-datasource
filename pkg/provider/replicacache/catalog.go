package replicacache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// catalogTTL bounds how stale the catalogue may be. Ten minutes matches the
// NetBox provider's schema cache: long enough that a dashboard refresh never
// pays for it, short enough that a newly fed entity shows up without a
// restart.
const catalogTTL = 10 * time.Minute

// catalog is GET /v1/_meta/schema, parsed. It is the one thing the provider
// reads about the deployment: which entities exist, what columns and types
// they have, which operators each takes, which columns reference which
// entity and whether that target has data, how fresh each entity is, and
// which NetBox the replica mirrors. Everything that used to be sampled,
// derived or guessed comes from here.
type catalog struct {
	SnapshotComplete bool
	// NetBoxURL is the instance the replica mirrors, "" when the route omits
	// it. linkBase says what the links are built on then.
	NetBoxURL string
	// ContainsMaxValues is the most values one contains filter takes, which the
	// schema route states under filter_limits (v1.39, the build that added the
	// operator: 1000). 0 when it states none — a build before containment, whose
	// prefix column lists no contains — and NetBox's contains filter is then
	// refused rather than sent as an operator the build answers with a 400.
	ContainsMaxValues int
	// Entities is keyed by object type ("dcim/devices"), the route path minus
	// its "/v1/" prefix — the same value a saved query names in NetBox mode.
	Entities map[string]entity

	// tables is the object type each table is served as: the way from one of
	// NetBox's models to the entity serving it (servedTable), which every
	// filter on a related object asks, and the editor once per such filter.
	// Built on first use, once — a catalogue is not changed after it is read.
	tablesOnce sync.Once
	tables     map[string]string
}

// offersContains reports whether this replica-cache build has the containment
// operator, by its schema route: v1.39 and later state its limit, and an older
// build, whose answer to the operator is a 400, states none.
func (c *catalog) offersContains() bool {
	return c != nil && c.ContainsMaxValues > 0
}

type entity struct {
	// Table is the replica table the entity reads: NetBox's own name for it
	// (dcim_device) on a NetBox model, whatever the replica calls a plugin's. It
	// is what ties an object type to the model NetBox's filtersets were read
	// from, so the filter vocabulary is looked up by it (see vocabFor).
	Table      string
	PrimaryKey string
	Ingested   bool
	DataAsOf   *time.Time
	// DataAsOfRaw is a commit time the route reported but this datasource
	// could not read, kept so the result can say so instead of passing it
	// off as "no commit time".
	DataAsOfRaw string
	Columns     []column // in the table's ordinal order
	// VirtualFilters are the filters the entity answers without a column of
	// its own, by name, with their operators: tag_id with eq, on the object
	// types the replica joins to extras_taggeditem.
	VirtualFilters map[string][]string
}

// virtualFilter is the operators of a filter the entity answers without a
// column of its own, or false when it has no such filter.
func (e entity) virtualFilter(name string) ([]string, bool) {
	ops, ok := e.VirtualFilters[name]
	return ops, ok
}

type column struct {
	Name      string
	Type      string // DuckDB vocabulary, verbatim (VARCHAR, BIGINT, BOOLEAN, …), but DECIMAL(p,s) for a marked decimal (schemaColumn.columnType)
	Nullable  bool
	Operators []string // eq gt lt in isnull; ilike on VARCHAR; istartswith iendswith iexact on VARCHAR from v1.37; host on IP address columns from v1.38
	Ref       *reference
}

// reference is the declared foreign key: the entity a column points at, the
// expand= key that resolves it, the target columns in preference order (the
// first supplies the bare <key> column, the rest <key>_<col>), and whether the
// target has received data on this tenant. The map is static; coverage is per
// tenant, and only Available says whether expanding does anything.
type reference struct {
	Path      string
	ExpandKey string
	Columns   []string
	Available bool
}

// servedTable is the entity the catalogue serves a table as (NetBox's table
// for one of its models: dcim_site for dcim.site), and its object type; false
// when the replica serves no such table. A table is one entity's on every
// catalogue measured (v1.40.1: 76 entities, 76 tables); were two to share one,
// the first object type in order would answer, as the index keeps it.
func (c *catalog) servedTable(table string) (string, entity, bool) {
	if c == nil {
		return "", entity{}, false
	}
	c.tablesOnce.Do(func() {
		c.tables = make(map[string]string, len(c.Entities))
		for _, objectType := range slices.Sorted(maps.Keys(c.Entities)) {
			if _, taken := c.tables[c.Entities[objectType].Table]; !taken {
				c.tables[c.Entities[objectType].Table] = objectType
			}
		}
	})
	objectType, ok := c.tables[table]
	if !ok {
		return "", entity{}, false
	}
	return objectType, c.Entities[objectType], true
}

func (e entity) column(name string) (column, bool) {
	for _, c := range e.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return column{}, false
}

// pk is the primary key column: "id" on nearly every entity, but not all —
// core/object-types is keyed by contenttype_ptr_id — and the catalogue says
// which. Every read of a row's identity goes through it.
func (e entity) pk() string {
	if e.PrimaryKey == "" {
		return "id"
	}
	return e.PrimaryKey
}

// has reports whether name is a stored column of the entity — what fields=,
// sort= and filter[] may name directly.
func (e entity) has(name string) bool { _, ok := e.column(name); return ok }

// expandedColumn reports whether name is a column an expansion adds — the bare
// <key> or <key>_<col> of some reference, available or not — returning the
// referencing column and the target column it stands for. "Or not" matters: a
// filter on an unfed target has to be refused by naming the target, which
// takes finding the reference first.
func (e entity) expandedColumn(name string) (column, string, bool) {
	for _, c := range e.Columns {
		if c.Ref == nil {
			continue
		}
		if name == c.Ref.ExpandKey {
			return c, c.Ref.Columns[0], true
		}
		for _, col := range c.Ref.Columns[1:] {
			if name == c.Ref.ExpandKey+"_"+col {
				return c, col, true
			}
		}
	}
	return column{}, "", false
}

// expandedColumns lists the derived columns every AVAILABLE reference adds
// under expand=, in catalogue order: <key>, then <key>_<col> for the target's
// remaining columns. An unavailable reference adds nothing; expanding it would
// return the raw id alone, and a column that can never fill must not be
// offered.
func (e entity) expandedColumns() []string {
	var out []string
	for _, c := range e.Columns {
		if c.Ref == nil || !c.Ref.Available {
			continue
		}
		out = append(out, c.Ref.ExpandKey)
		for _, col := range c.Ref.Columns[1:] {
			out = append(out, c.Ref.ExpandKey+"_"+col)
		}
	}
	return out
}

// fieldTypeOf maps the catalogue's DuckDB type onto the seam's four types.
// Timestamps are VARCHAR on every tenant today; when a tenant flips
// them to TIMESTAMP the column becomes time here without a code change.
func fieldTypeOf(duck string) provider.FieldType {
	t := strings.ToUpper(duck)
	switch {
	case t == "BOOLEAN":
		return provider.FieldTypeBoolean
	case strings.HasPrefix(t, "TIMESTAMP"), t == "DATE":
		return provider.FieldTypeTime
	case t == "BIGINT", t == "INTEGER", t == "SMALLINT", t == "TINYINT", t == "HUGEINT",
		t == "DOUBLE", t == "FLOAT", t == "REAL", strings.HasPrefix(t, "DECIMAL"):
		return provider.FieldTypeNumber
	}
	return provider.FieldTypeString
}

// splitEntity divides an object type into its app and its model.
//
// It splits at the LAST slash, not the first, because a plugin's models sit
// one level deeper: plugins/acme/widgets is the widgets model of the
// plugins/acme app. Splitting at the first slash made the app "plugins" and
// the model "acme/widgets".
func splitEntity(e string) (app, model string) {
	if i := strings.LastIndexByte(e, '/'); i >= 0 {
		return e[:i], e[i+1:]
	}
	return "", e
}

// schemaDoc is the wire shape of GET /v1/_meta/schema.
type schemaDoc struct {
	SnapshotComplete bool                    `json:"snapshot_complete"`
	NetBoxURL        string                  `json:"netbox_url"`
	Entities         map[string]schemaEntity `json:"entities"`
	// FilterLimits is read by containsLimit, not decoded here: the block is
	// optional, and one that cannot be read must not cost the whole catalogue.
	FilterLimits json.RawMessage `json:"filter_limits"`
}

type schemaEntity struct {
	Table      string         `json:"table"`
	PrimaryKey string         `json:"primary_key"`
	Ingested   bool           `json:"ingested"`
	DataAsOf   *string        `json:"data_as_of"`
	Columns    []schemaColumn `json:"columns"`
	// VirtualFilters is read by toEntity, not decoded here: absent on every
	// entity but those the replica tags, and one that cannot be read must not
	// cost the whole catalogue (as filter_limits).
	VirtualFilters json.RawMessage `json:"virtual_filters"`
}

type schemaVirtualFilter struct {
	Name      string   `json:"name"`
	Operators []string `json:"operators"`
}

type schemaColumn struct {
	Name       string           `json:"name"`
	Type       string           `json:"type"`
	Nullable   bool             `json:"nullable"`
	Operators  []string         `json:"operators"`
	References *schemaReference `json:"references"`
	// LogicalType DECIMAL, with Precision and Scale, marks a text column whose
	// values are NetBox decimals the replica compares and sorts as numbers
	// (replica-cache's DATA-457); absent everywhere else.
	LogicalType string `json:"logical_type"`
	Precision   int    `json:"precision"`
	Scale       int    `json:"scale"`
}

// columnType is the type the datasource reads a column as: the catalogue's,
// but DECIMAL(p,s) for a text column the schema marks DECIMAL, which the
// replica filters and sorts as that number while it stores and returns the
// text. Read as DECIMAL, the column takes every step a DECIMAL column takes:
// comparisons and equality on its scale (comparisons.go), NetBox's decimal
// filters (vocabEntryOf), exact matches on the rows read (negations.go) and
// numbers in the result (showDecimals). A marker that cannot be a DECIMAL (no
// precision, a scale past it, past DuckDB's 38 digits), or one on a column that
// is not text, is ignored, and the column is read as the catalogue types it.
func (sc schemaColumn) columnType() string {
	if sc.LogicalType != "DECIMAL" || !isTextType(sc.Type) ||
		sc.Precision < 1 || sc.Precision > 38 || sc.Scale < 0 || sc.Scale > sc.Precision {
		return sc.Type
	}
	return fmt.Sprintf("DECIMAL(%d,%d)", sc.Precision, sc.Scale)
}

type schemaReference struct {
	Path      string   `json:"path"`
	ExpandKey string   `json:"expand_key"`
	Columns   []string `json:"columns"`
	Available bool     `json:"available"`
}

func (doc schemaDoc) toCatalog() (*catalog, error) {
	if len(doc.Entities) == 0 {
		return nil, &TransportError{
			Op:      "listing object types",
			Err:     errEmptyCatalogue,
			Message: "Replica cache returned an empty catalogue, so no object types could be listed. The service is reachable but answered with nothing usable; retry, and check the replica-cache URL and NetBox instance ID.",
		}
	}
	out := &catalog{
		SnapshotComplete:  doc.SnapshotComplete,
		NetBoxURL:         linkBaseOf(doc.NetBoxURL),
		ContainsMaxValues: containsLimit(doc.FilterLimits),
		Entities:          make(map[string]entity, len(doc.Entities)),
	}
	for path, se := range doc.Entities {
		out.Entities[strings.TrimPrefix(path, "/v1/")] = se.toEntity()
	}
	return out, nil
}

// linkBaseOf accepts a NetBox URL as a link base only when it is an http(s) URL
// with a host: the route's netbox_url is upstream-controlled and the Browser
// URL is typed into a form, and either becomes the target of every "View in
// NetBox" link. Normalised as the NetBox provider normalises its own URL — no
// trailing slash, no /api — so both build the same paths. Anything else is
// ignored, and that source gives no link base.
func linkBaseOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	// A query string, a fragment or credentials cannot be part of a base
	// that paths are appended to; dropped rather than pasted into every link.
	u.RawQuery, u.Fragment, u.RawFragment, u.User = "", "", "", nil
	base := strings.TrimRight(u.String(), "/")
	return strings.TrimSuffix(base, "/api")
}

// containsLimit reads filter_limits.contains.max_values: 1000 on every build
// since v1.39, absent before it. Anything but a positive whole number there —
// a block of another shape, a limit of none — is no limit, which reads as a
// build without containment, instead of a catalogue that cannot be decoded.
func containsLimit(raw json.RawMessage) int {
	var limits struct {
		Contains struct {
			MaxValues int `json:"max_values"`
		} `json:"contains"`
	}
	if json.Unmarshal(raw, &limits) != nil || limits.Contains.MaxValues < 1 {
		return 0
	}
	return limits.Contains.MaxValues
}

// dataAsOfLayouts is what the route sends (RFC3339) first, then the common
// shapes a timestamp arrives in when it does not: without fractional seconds
// or a zone, with a space, with a zone written without its colon.
var dataAsOfLayouts = []string{
	time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04:05Z0700",
}

// parseDataAsOf reads a commit instant; a layout without a zone is UTC, which
// is what the replica writes.
func parseDataAsOf(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	for _, layout := range dataAsOfLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func (se schemaEntity) toEntity() entity {
	e := entity{Table: se.Table, PrimaryKey: se.PrimaryKey, Ingested: se.Ingested}
	if se.DataAsOf != nil {
		if t, ok := parseDataAsOf(*se.DataAsOf); ok {
			e.DataAsOf = &t
		} else {
			e.DataAsOfRaw = *se.DataAsOf
		}
	}
	for _, sc := range se.Columns {
		col := column{Name: sc.Name, Type: sc.columnType(), Nullable: sc.Nullable, Operators: sc.Operators}
		if r := sc.References; r != nil && r.ExpandKey != "" && len(r.Columns) > 0 {
			col.Ref = &reference{Path: r.Path, ExpandKey: r.ExpandKey, Columns: r.Columns, Available: r.Available}
		}
		e.Columns = append(e.Columns, col)
	}
	e.VirtualFilters = virtualFilters(se.VirtualFilters)
	return e
}

// virtualFilters reads an entity's virtual_filters; a block of another shape is
// none.
func virtualFilters(raw json.RawMessage) map[string][]string {
	var vfs []schemaVirtualFilter
	if len(raw) == 0 || json.Unmarshal(raw, &vfs) != nil {
		return nil
	}
	var out map[string][]string
	for _, vf := range vfs {
		if vf.Name == "" {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		out[vf.Name] = vf.Operators
	}
	return out
}

// SchemaRouteMissingError is a replica-cache build from before the schema
// route (v1.35, 2026-09-11): the service itself answered 404 for it. Nothing
// here works without the route, so Save & Test says exactly that rather than
// reporting an empty deployment. A 404 that is not the service's own — an
// HTML page from a proxy, a wrong path — is a wrong URL and keeps the plain
// classification, which points at the setting.
type SchemaRouteMissingError struct{}

func (e *SchemaRouteMissingError) Error() string {
	return "replica-cache has no GET /v1/_meta/schema route"
}

func (e *SchemaRouteMissingError) Classification() *provider.UpstreamError {
	return &provider.UpstreamError{
		Kind:   provider.ErrorKindUpstream,
		Status: 404,
		Detail: "This replica-cache build predates the schema route this datasource needs (v1.35 or later), or the replica-cache URL does not point at the service. Check the URL, then ask NetBox Labs to upgrade the replica.",
	}
}

func (c *Client) fetchCatalog(ctx context.Context) (*catalog, error) {
	var doc schemaDoc
	if err := c.get(ctx, "/v1/_meta/schema", nil, &doc); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == 404 && apiErr.Message != "" {
			return nil, &SchemaRouteMissingError{}
		}
		return nil, err
	}
	return doc.toCatalog()
}

// flight is one in-progress fetch that concurrent callers share, so twenty
// panels refreshing together fetch the ~100 KB catalogue once rather than
// twenty times, on a cold start and at every TTL boundary alike. done is
// closed when the fetch ends; the result is read after that.
//
// The fetch runs detached from the caller that started it (see run): its
// answer is every waiter's answer, so a panel navigating away must not fail
// nineteen others with "context canceled". Each waiter, the starter included,
// still gives up on its own context.
type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// flightBudget bounds a detached fetch, which no caller's context bounds any
// more. Generous: the catalogue is one ~100 KB document, the names read one
// small page, and the HTTP client has its own timeout underneath.
const flightBudget = 60 * time.Second

// run performs fetch on a goroutine, under ctx's values but not its
// cancellation, and stores the outcome; finish runs under the owner's lock
// before done is closed, so the cache and the flight pointer are updated
// before any waiter reads them.
func (f *flight[T]) run(ctx context.Context, fetch func(context.Context) (T, error), finish func(T, error)) {
	go func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flightBudget)
		defer cancel()
		val, err := fetch(dctx)
		finish(val, err)
		f.val, f.err = val, err
		close(f.done)
	}()
}

func (f *flight[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// catalogue returns the cached catalogue, fetching when absent or expired.
// force bypasses the cache (the health check, so Save & Test cannot pass on a
// stale answer after a token revocation). A failed fetch is never cached.
func (p *Provider) catalogue(ctx context.Context, force bool) (*catalog, error) {
	p.catMu.Lock()
	if !force && p.cat != nil && time.Now().Before(p.catExpires) {
		c := p.cat
		p.catMu.Unlock()
		return c, nil
	}
	if fl := p.catFlight; fl != nil && !force {
		p.catMu.Unlock()
		return fl.wait(ctx)
	}
	fl := &flight[*catalog]{done: make(chan struct{})}
	p.catFlight = fl
	p.catMu.Unlock()

	fl.run(ctx, p.client.fetchCatalog, func(c *catalog, err error) {
		p.catMu.Lock()
		defer p.catMu.Unlock()
		if err == nil {
			p.cat, p.catExpires = c, time.Now().Add(catalogTTL)
		}
		if p.catFlight == fl {
			p.catFlight = nil
		}
	})
	return fl.wait(ctx)
}
