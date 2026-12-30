package plugin

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/log"
	"github.com/grafana/grafana-plugin-sdk-go/data"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/models"
	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider/netbox"
)

// queryType discriminates the kinds of query the editor can issue.
const (
	queryTypeObjects       = "objects"
	queryTypeAnnotations   = "annotations"
	queryTypeIPEnrichment  = "ip-enrichment"
	queryTypeTopology      = "topology"
	queryTypeTopologyEdges = "topology-edges"
)

// ipSourceScope is the IPSource value that lists a NetBox scope instead of
// resolving a caller-supplied IP list.
const ipSourceScope = "scope"

// queryModel is the JSON shape sent by the frontend query/variable/annotation
// editors.
type queryModel struct {
	QueryType  string            `json:"queryType"`
	ObjectType string            `json:"objectType"`
	Filters    []provider.Filter `json:"filters"`
	Fields     []string          `json:"fields"`
	// Ordering names the field NetBox should sort by, "-" prefixed for descending
	// (e.g. "name", "-last_updated"). Empty is NetBox's natural order. The
	// provider decides whether it can be honored (see netbox/ordering.go) and says
	// so in a note when it cannot, so nothing here validates it.
	Ordering string `json:"ordering"`
	Limit    int    `json:"limit"`
	// JoinKeys derive extra key columns so the result lines up with metric labels.
	JoinKeys []joinKey `json:"joinKeys"`
	// Count, when true on an objects query, returns a single-value numeric
	// "count" frame (row count) instead of the table — used by alert rules.
	Count bool `json:"count"`
	// AlertTable, when true on an objects query, reshapes the result into the
	// tabular form Grafana alerting evaluates: string label columns plus one
	// numeric "value" column, one alert instance per row. Count wins if both
	// are set.
	AlertTable bool `json:"alertTable"`
	// ValueField names the column that supplies the numeric value for
	// AlertTable (e.g. "utilization"). Empty means a constant 1 per row.
	ValueField string `json:"valueField"`
	// ObjectTypes optionally restricts annotation queries to specific NetBox
	// content types (e.g. "dcim.device").
	ObjectTypes []string `json:"objectTypes"`
	// IPs (for ip-enrichment) is a free-form list of IPs separated by commas,
	// whitespace or newlines; supports interpolated $variables.
	IPs string `json:"ips"`
	// IPSource (for ip-enrichment) says where the addresses come from: "list"
	// (or empty) resolves the IPs in IPs; "scope" lists every address NetBox
	// holds under Filters (ipam/ip-addresses filters) and enriches those. Scope
	// is the alert-rule path — a rule cannot supply an IP list, but it can join a
	// metric's IP against this table in a SQL expression.
	IPSource string `json:"ipSource"`
	// ContextFields (for ip-enrichment) selects which context columns to
	// return (see provider.IPEnrichColumns).
	ContextFields []string `json:"contextFields"`
	// ConnectedOnly (for topology) drops devices with no inter-device cable.
	ConnectedOnly bool `json:"connectedOnly"`
	// Connections (for topology): "logical" (default — NetBox cable paths) or
	// "physical" (raw cables; panels appear as nodes).
	Connections string `json:"connections"`
	// Branch, when set, is a netbox-branching schema id; the query (and every
	// upstream request it makes) targets that branch via the X-NetBox-Branch
	// header. Empty targets the default (main) branch.
	Branch string `json:"branch"`
	// ScopeType and Scope (for annotations) scope the query to objects: an
	// app_label.model, and names or ids, comma-separated, interpolated with the
	// csv format. ScopeSet says a scope was configured before interpolation, so
	// an empty variable is an error rather than all of NetBox. ScopeMatch is
	// "name" (or empty) or "id".
	ScopeType string `json:"scopeType"`
	// ScopeTypeSet says a Scope type was configured before interpolation, so an
	// empty variable is an error rather than the default type.
	ScopeTypeSet bool      `json:"scopeTypeSet"`
	Scope        scopeText `json:"scope"`
	ScopeSet     bool      `json:"scopeSet"`
	ScopeMatch   string    `json:"scopeMatch"`
	// Actions, ChangedFields and Journal (for annotations) narrow the change
	// markers to some actions and changed fields, and add journal entries.
	Actions       []string `json:"actions"`
	ChangedFields []string `json:"changedFields"`
	Journal       bool     `json:"journal"`
	// IncludeDescendants (for annotations) adds changes to what is attached to
	// the scope. Kept raw and read leniently (models.ReadsAsOff): absent means
	// on, so dashboards saved before the field existed get descendants, and a
	// provisioned "off" is off rather than a query that fails to decode.
	IncludeDescendants json.RawMessage `json:"includeDescendants"`
}

// scopeText is an annotation's scope as the query JSON carries it: a string,
// or a bare number, as a stored dashboard can hold ("scope": 17), read as its
// text. A query reaches the backend without the frontend's interpolation on a
// public dashboard, so the number can't be left to the frontend. null is
// empty; anything else is refused as a string field refuses it.
type scopeText string

func (s *scopeText) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	switch v := v.(type) {
	case nil:
	case string:
		*s = scopeText(v)
	case json.Number:
		*s = scopeText(v)
	default:
		kind := "array"
		switch v.(type) {
		case bool:
			kind = "bool"
		case map[string]any:
			kind = "object"
		}
		// The field is named here: since Go 1.27, encoding/json no longer adds
		// the struct and field to an error an UnmarshalJSON method returns, and
		// without them the refusal doesn't say which field was wrong.
		return &json.UnmarshalTypeError{Value: kind, Type: reflect.TypeFor[string](), Struct: "queryModel", Field: "scope"}
	}
	return nil
}

// withAnnotationErrorMarker adds to an annotation query's error response its
// error as one marker at the range's end: scenes dashboards drop an annotation
// query's error, so without it the query fails with nothing to say why.
func withAnnotationErrorMarker(resp backend.DataResponse, q backend.DataQuery) backend.DataResponse {
	marker := annotationErrorFrame(resp.Error.Error(), q.TimeRange.To)
	marker.RefID = q.RefID
	resp.Frames = data.Frames{marker}
	return resp
}

// query executes a single query and returns its data response.
//
// c says what will read the frames (see consumer and requestConsumer). It is an
// explicit parameter rather than something read back out of the context so that
// every future call site is forced by the compiler to state which it is: getting
// it wrong in the silent direction means alerting, or computing an expression, on
// data the query itself knows is incomplete.
func (d *Datasource) query(ctx context.Context, q backend.DataQuery, c consumer) backend.DataResponse {
	var qm queryModel
	if err := json.Unmarshal(q.JSON, &qm); err != nil {
		resp := backend.ErrDataResponse(backend.StatusBadRequest, fmt.Sprintf("json unmarshal: %v", err))
		// An annotation query gets the marker its other errors get, or a scenes
		// dashboard drops the error and shows nothing. The query type is read on
		// its own, since the whole model didn't decode.
		var kind struct {
			QueryType string `json:"queryType"`
		}
		if json.Unmarshal(q.JSON, &kind) == nil && kind.QueryType == queryTypeAnnotations {
			return withAnnotationErrorMarker(resp, q)
		}
		return resp
	}

	// Once, here, so no branch below can forget it (see dropAllFilters).
	qm.Filters = dropAllFilters(qm.Filters)

	// Scope every request this query makes to the selected branch (no-op when empty).
	ctx = provider.WithBranch(ctx, qm.Branch)

	switch qm.QueryType {
	case queryTypeAnnotations:
		scope, scopeAll := parseScope(string(qm.Scope))
		changes, err := d.provider.Changes(ctx, provider.ChangeSpec{
			From:         q.TimeRange.From,
			To:           q.TimeRange.To,
			ObjectTypes:  qm.ObjectTypes,
			Limit:        qm.Limit,
			ScopeType:    qm.ScopeType,
			ScopeTypeSet: qm.ScopeTypeSet,
			Scope:        scope,
			// A caller that sends a scope without scopeSet still configured one.
			ScopeSet:      qm.ScopeSet || strings.TrimSpace(string(qm.Scope)) != "",
			ScopeAll:      scopeAll,
			ScopeMatch:    qm.ScopeMatch,
			Actions:       qm.Actions,
			ChangedFields: qm.ChangedFields,
			Journal:       qm.Journal,
			Descendants:   !models.ReadsAsOff(qm.IncludeDescendants),
		})
		if err != nil {
			return withAnnotationErrorMarker(d.queryErrorResponse(err), q)
		}
		for i := range changes {
			// These markers are warnings: the change log's own markers are all there.
			var logMsg string
			var text func(error, bool) string
			switch changes[i].Kind {
			case provider.ChangeKindDescendantsError:
				logMsg, text = "netbox descendants error", descendantsErrorText
			case provider.ChangeKindJournalError:
				logMsg, text = "netbox journal error", journalErrorText
			default:
				continue
			}
			err := changes[i].Err
			if err == nil {
				err = errors.New("unknown error")
			}
			log.DefaultLogger.Warn(logMsg, "detail", sanitizeLog(err.Error()))
			changes[i].Message = text(err, d.viaProxy)
		}
		if d.cfg.PublicURL != "" {
			internal, public := trimBase(d.provider.BaseURL()), trimBase(d.cfg.PublicURL)
			for i := range changes {
				changes[i].URL = rewriteLinkURL(changes[i].URL, internal, public)
			}
		}
		frame := buildAnnotationsFrame(changes)
		frame.RefID = q.RefID
		return backend.DataResponse{Frames: data.Frames{frame}}

	case queryTypeIPEnrichment:
		// A join key's source has to be in the REQUEST, not just in the editor:
		// ResolveIPs projects each row down to the fields asked for, so a source
		// outside the context selection was gone before applyJoinKeys could read
		// it and the output column came out empty for every row. joinOnly names
		// the fields fetched only for that, dropped again below so the join does
		// not silently add a column to the table. See ipEnrichFields.
		fields, joinOnly := ipEnrichFields(qm.ContextFields, qm.JoinKeys)
		var res *provider.Result
		var err error
		noun := nounIPs
		if qm.IPSource == ipSourceScope {
			// The filter rows are the scope. $__all rows are already gone
			// (dropAllFilters ran before the switch), so "All" narrows nothing here
			// either. Total counts address records, so the notices say so.
			//
			// A scope with no effective filter is the whole ipam/ip-addresses
			// table, up to the row cap, on every evaluation — never what a rule
			// meant, and the editor holds such a query back. A provisioned rule or
			// an API caller has no editor, so it is refused here too, and the list
			// path's "nothing to resolve" empty response would be the wrong answer:
			// silence is how a rule over an unscoped table would fail.
			if !netbox.FiltersNarrow(qm.Filters) {
				return backend.ErrDataResponse(backend.StatusBadRequest, scopeNeedsAFilter(d.cfg.Mode))
			}
			noun = nounScope
			res, err = d.provider.ResolveScope(ctx, qm.Filters, fields, qm.Limit)
		} else {
			// The list IS the input here, so All has nothing to drop and resolves
			// nothing — the same as an empty list — rather than asking NetBox for an
			// address called $__all. Same token, same meaning as on a filter row.
			ips := slices.DeleteFunc(splitList(qm.IPs), func(ip string) bool { return ip == allFilterValue })
			if len(ips) == 0 {
				return backend.DataResponse{}
			}
			res, err = d.provider.ResolveIPs(ctx, ips, fields, qm.Limit)
		}
		if err != nil {
			return d.queryErrorResponse(err)
		}
		// Alert evaluation converts this frame to numeric-multi and drops
		// meta.notices, so the truncation and degradation notices appended below
		// are invisible to a rule — reproduced: 5 IPs at limit 2, reduce +
		// threshold, HTTP 200 with no error and no notices key. A rule must
		// therefore fail rather than evaluate on a partial or degraded answer,
		// which is what the objects branch already does via its alertTable flag.
		// Dashboards keep the opposite policy — partial beats none, with the gap
		// stated in a notice — which is exactly why this is gated on the consumer
		// and not applied unconditionally.
		//
		// An expression is the same reader as a rule here: it drops meta.notices
		// too, so c.strict() covers both (see consumer).
		if c.strict() {
			// ResolveIPs caps nothing today, so the cap check inside cannot fire from
			// here. It runs anyway because the alternative is the bug this exists
			// for in reverse: a strict path that silently ignores a new Result field
			// is exactly how a deliberate cap ended up evaluating as a column of
			// zeroes.
			if msg := d.refuse(c, res, noun); msg != "" {
				return backend.ErrDataResponse(backend.StatusBadRequest, msg)
			}
		}
		applyJoinKeys(res, qm.JoinKeys)
		dropColumns(res, joinOnly)
		rewriteLinks(res, d.provider.BaseURL(), d.cfg.PublicURL)
		frame := buildFrame("ip-enrichment", res, d.provider.BaseURL())
		frame.RefID = q.RefID
		// Tell the user when this is only part of the answer. buildFrame always sets
		// Meta, so appending here is safe. Not nounObjects: a list query's Total
		// counts the IPs that were asked about, not objects that matched — plenty
		// of them match nothing — and a scope query's counts address records.
		frame.Meta.Notices = append(frame.Meta.Notices, resultNotices(res, qm.Limit, noun)...)
		return backend.DataResponse{Frames: data.Frames{frame}}

	case queryTypeTopology, queryTypeTopologyEdges:
		graph, err := d.provider.Topology(ctx, provider.TopologySpec{
			Filters: qm.Filters, Limit: qm.Limit,
			ConnectedOnly: qm.ConnectedOnly, Connections: qm.Connections,
			// The edges table answers "who are this device's neighbours", so a
			// link leaving the filtered set still names a real one. The node
			// graph wants it dropped instead, so nothing dangles off the picture.
			IncludeBoundaryPeers: qm.QueryType == queryTypeTopologyEdges,
		})
		if err != nil {
			return d.queryErrorResponse(err)
		}
		if qm.QueryType == queryTypeTopologyEdges {
			// A truncated traversal is not a smaller answer to this question, it is
			// a wrong one: the missing devices take their links with them, so a
			// device can appear to have lost its only healthy upstream. The
			// suppression recipe reads exactly that and would silence an alert that
			// should have paged. Refused for the same reason, and in the same
			// words, as the object and IP-enrichment alert paths. A SQL join reads
			// this table the same way, so an expression is refused as well.
			if c.strict() {
				if msg := graphTruncationError(c, graph); msg != "" {
					return backend.ErrDataResponse(backend.StatusBadRequest, msg)
				}
				// Edge-set gaps are refused too, and separately: a device whose
				// links could not all be read looks less connected than it is,
				// which reads as "no working path" and silences a page. Same
				// reason degradationError exists on the object path.
				if msg := graphDegradationError(c, graph); msg != "" {
					return backend.ErrDataResponse(backend.StatusBadRequest, msg)
				}
				// And Max data age, as the objects path applies it: a replica's
				// graph is as old as its oldest table, and a rule reading a
				// fabric hours behind as current suppresses on links that may
				// no longer exist.
				if msg := d.stalenessRefusal(c, &provider.Result{DataAsOf: graph.DataAsOf, SnapshotComplete: graph.SnapshotComplete}); msg != "" {
					return backend.ErrDataResponse(backend.StatusBadRequest, msg)
				}
			}
			// No link rewriting: the edges table carries no URLs. It is data for a
			// join, not something a user clicks.
			frame := buildTopologyEdgesFrame(graph)
			frame.RefID = q.RefID
			frame.Meta.Notices = append(frame.Meta.Notices, noteNotices(graph.Notes)...)
			return backend.DataResponse{Frames: data.Frames{frame}}
		}
		rewriteGraphLinks(graph, d.provider.BaseURL(), d.cfg.PublicURL)
		frames := buildNodeGraphFrames(graph)
		for _, f := range frames {
			f.RefID = q.RefID
		}
		// The nodes frame says what the edges table says: the device cap and
		// any links that could not be read, then the graph's notes (a replica's
		// "Data as of"), as a table carries a result's.
		frames[0].Meta.Notices = append(frames[0].Meta.Notices, graphNotices(graph)...)
		frames[0].Meta.Notices = append(frames[0].Meta.Notices, noteNotices(graph.Notes)...)
		return backend.DataResponse{Frames: frames}
	}

	if strings.Trim(qm.ObjectType, "/") == "" {
		// Nothing selected yet, slashes alone naming none either (the provider
		// trims them); return an empty response.
		return backend.DataResponse{}
	}

	if qm.Count {
		// Count returns the total number of matching objects (from the source's
		// list envelope), independent of the row limit. Fetch minimally — we need
		// the total, not a page of rows: CountOnly says so out loud, which lets
		// the provider skip the per-row work NetBox would otherwise do to build a
		// row nothing here reads. It also forbids any access path that cannot
		// report a total, which is the whole content of this frame.
		res, err := d.provider.Query(ctx, provider.QuerySpec{
			ObjectType: qm.ObjectType,
			Filters:    qm.Filters,
			Limit:      1,
			CountOnly:  true,
		})
		if err != nil {
			return d.queryErrorResponse(err)
		}
		// A count is a rule's input as much as the alert table is, and it has
		// no rows to reveal anything: a loading replica (a degradation warning)
		// or stale data refuses it for a strict consumer exactly as they refuse
		// the row shapes. Not the truncation check — a count reads Total and
		// returns one row by design.
		if msg := d.refuseCount(c, res); msg != "" {
			return backend.ErrDataResponse(backend.StatusBadRequest, msg)
		}
		frame := buildCountFrame(qm.ObjectType, res.Total)
		frame.RefID = q.RefID
		// A dashboard was let through: state the gap on the frame as the row
		// shapes do. Not resultNotices — its truncation notice would read
		// "Showing 1 of N" on every count, since one row is fetched beside the
		// total by design. buildCountFrame always sets Meta.
		frame.Meta.Notices = append(frame.Meta.Notices, reportedNotices(res)...)
		return backend.DataResponse{Frames: data.Frames{frame}}
	}

	if qm.AlertTable {
		fields, keyFields := qm.Fields, joinKeySources(qm.JoinKeys)
		// The provider has to be told the value field is read, and where depends on
		// the selection. Among Return fields it is one more of them. "All columns"
		// is Fields left empty, which a provider reads as no selection at all, so
		// adding it there would narrow the result to that one column and cost the
		// rule its labels; as a key field it is read without being displayed, and a
		// column the provider cannot produce is reported by it, in its own words,
		// instead of being found missing here with no reason to give.
		if qm.ValueField != "" && !slices.Contains(fields, qm.ValueField) {
			switch {
			case len(fields) > 0:
				fields = append(slices.Clone(fields), qm.ValueField)
			case !slices.Contains(keyFields, qm.ValueField):
				keyFields = append(keyFields, qm.ValueField)
			}
		}
		// With every column, a nested Value field isn't among them: it is read
		// as a key field (above), and made a column below.
		nestedValue := len(fields) == 0 && netbox.IsNestedColumn(qm.ValueField)
		res, err := d.provider.Query(ctx, provider.QuerySpec{
			ObjectType: qm.ObjectType,
			Filters:    qm.Filters,
			Fields:     fields,
			KeyFields:  keyFields,
			Ordering:   queryOrdering(qm.Ordering, c),
			Limit:      qm.Limit,
		})
		if err != nil {
			return d.queryErrorResponse(err)
		}
		if nestedValue && !slices.Contains(res.Columns, qm.ValueField) {
			res.Columns = append(res.Columns, qm.ValueField)
		}
		// Only a result with rows can lack the value field. A provider names its
		// columns from the rows it returns, so an empty result has none to look in,
		// and a rule whose filter matches nothing — nothing offline, nothing over
		// the threshold — is the healthy evaluation, not an error to say "add it to
		// Return fields" about. It is not exempt from the checks below: a warning
		// or a truncation on an empty result still refuses it.
		if qm.ValueField != "" && len(res.Rows) > 0 && !slices.Contains(res.Columns, qm.ValueField) {
			return backend.ErrDataResponse(backend.StatusBadRequest, valueFieldMissing(res, qm.ValueField))
		}
		// Grafana alert evaluation cannot see frame notices, so an alert-shaped
		// result that is truncated, capped or degraded must fail loudly instead of
		// alerting on an arbitrary subset or on values that were never measured.
		// Unconditional, unlike the other branches: asking for this shape is
		// asking for a rule's input, whoever is asking. See resultRefusal for the
		// three checks and why they run in that order; refuse adds the
		// datasource's staleness rule after them.
		if msg := d.refuse(c, res, nounObjects); msg != "" {
			return backend.ErrDataResponse(backend.StatusBadRequest, msg)
		}
		applyJoinKeys(res, qm.JoinKeys)
		rewriteLinks(res, d.provider.BaseURL(), d.cfg.PublicURL)
		frame, err := buildAlertFrame(qm.ObjectType, res, qm.ValueField)
		if err != nil {
			return backend.ErrDataResponse(backend.StatusBadRequest, err.Error())
		}
		frame.RefID = q.RefID
		// For the editor's preview and a dashboard: what the result says about
		// itself, such as a sort the server couldn't apply. Alert evaluation
		// reads no notices, which is why the refusal above runs first.
		frame.Meta.Notices = append(frame.Meta.Notices, resultNotices(res, qm.Limit, nounObjects)...)
		return backend.DataResponse{Frames: data.Frames{frame}}
	}

	res, err := d.provider.Query(ctx, provider.QuerySpec{
		ObjectType: qm.ObjectType,
		Filters:    qm.Filters,
		Fields:     qm.Fields,
		// A join key reads its source out of the row, which a provider that
		// fetches only the selected fields would otherwise never have fetched.
		// See joinKeySources.
		KeyFields: joinKeySources(qm.JoinKeys),
		Ordering:  queryOrdering(qm.Ordering, c),
		Limit:     qm.Limit,
		// A DASHBOARD table is the one thing that can present a result with no
		// match count: a missing Total costs it the "showing 100 of N" notice and
		// nothing else, and the provider replaces that with a note saying the
		// count is unavailable. It is what lets a datasource opt into cursor
		// paging for its panels without touching alerting, where Total decides
		// whether the rule fires at all. Not set on the count or alert-table
		// branches above, deliberately.
		//
		// And not set for an alert evaluation here either, which is why the
		// consumer is read. The alertTable flag is the rule author's choice of frame
		// SHAPE, not a statement about who is asking: an ordinary objects query
		// is a perfectly valid alert-rule query (the editor defaults alertTable
		// to false), and with fast paging on it used to reach this line and
		// evaluate the 100 lowest-ID rows with Total 0 — an arbitrary subset
		// reported as "nothing matched", the truncation guard blind because it
		// compares against that same zero, and the gap stated only in a frame
		// notice, which alert evaluation drops. Gating on the consumer is what makes
		// "alert rules are unaffected by fast paging" — README, the config
		// switch, models.PluginSettings — true of EVERY rule rather than only the
		// two shapes above. It costs an alert rule on a multi-million-row model
		// the count it was skipping; that is the same trade the count and
		// alert-table paths already make, and correctness is the side it is made
		// on.
		//
		// An expression-consumed query is in the same position: its truncation
		// guard below reads Total, so it needs the real count as well.
		AllowUncounted: !c.strict(),
	})
	if err != nil {
		return d.queryErrorResponse(err)
	}

	// The same argument that gates the paging above applies to the RESULT: an
	// ordinary objects query is a perfectly valid alert-rule query, so this branch
	// serves alert evaluation too, and alert evaluation drops meta.notices — the
	// notices appended below are invisible to a rule. A capped or degraded result
	// therefore has to fail here exactly as it does on the alertTable branch, or a
	// row whose utilization was never measured reaches the rule blank and a
	// "utilization > 90" rule silently stops firing for it.
	//
	// resultRefusal runs the same three checks, in the same order, as the
	// alertTable branch.
	//
	// Only for a strict consumer. A dashboard keeps partial-beats-none: it shows
	// the same gap as a frame notice below and a partial answer there is useful.
	//
	// A query feeding an expression is strict for the alert's reason exactly: the
	// expression drops meta.notices. Measured live, a SQL join over dcim/devices
	// at limit 5 of 15 put "AMS1: 5" on the panel with no notice anywhere.
	if c.strict() {
		// This branch sets AllowUncounted false for a strict consumer precisely so
		// Total is a real count here — reading it is what makes that worth paying
		// for. Without the truncation check, an alert on the editor's DEFAULT query
		// shape evaluates whatever subset the row limit happened to return:
		// measured live, limit 2 against 4 matching prefixes evaluated two
		// instances and dropped an 86%-utilized prefix entirely, so a
		// "utilization > 90" rule never fired and nothing anywhere said why.
		if msg := d.refuse(c, res, nounObjects); msg != "" {
			return backend.ErrDataResponse(backend.StatusBadRequest, msg)
		}
	}

	applyJoinKeys(res, qm.JoinKeys)
	rewriteLinks(res, d.provider.BaseURL(), d.cfg.PublicURL)
	frame := buildFrame(qm.ObjectType, res, d.provider.BaseURL())
	frame.RefID = q.RefID
	// Tell the user when this is only part of the answer. buildFrame always sets
	// Meta, so appending here is safe.
	frame.Meta.Notices = append(frame.Meta.Notices, resultNotices(res, qm.Limit, nounObjects)...)
	return backend.DataResponse{Frames: data.Frames{frame}}
}

// queryOrdering returns the sort to push down for this call: the query's own
// choice for a dashboard, and none at all for an alert evaluation.
//
// An alert rule cannot see row order — evaluation reduces the frame to one
// instance per row — so the sort could only change a rule's answer by changing
// WHICH rows come back, and that can only happen when the result is truncated,
// which every alert path here already refuses outright (truncationError, with the
// count it compares against guaranteed by AllowUncounted being false for an
// alert). What the sort would change instead is the evaluation's cost: ordering
// 6.8M devices by role measured 27.6s against 0.9s natural, once per evaluation,
// forever.
//
// It mirrors AllowUncounted's polarity for the same reason. A future row-returning
// branch that forgets this helper sends the sort, which costs speed; one that
// forgot to drop it in the other direction would have cost an alert its answer.
//
// An expression-consumed query keeps its sort. It is strict about completeness
// for the alert's reason (see consumer), but the same frame may still be drawn
// in the panel beside the expression's output, where row order shows.
func queryOrdering(ordering string, c consumer) string {
	if c == consumerAlert {
		return ""
	}
	return ordering
}

// valueFieldMissing is the refusal for an alert table whose value field is not a
// column of its result. A provider that could not produce the column has usually
// said why, in a warning that quotes its name, and that sentence names the cause
// and what to use instead — which "add it to Return fields" cannot do for a
// column no selection brings back. The first warning that quotes the field is
// the message; with none, the field was simply not selected or does not exist,
// and the advice stands.
//
// Quoted as %q because that is how replica-cache writes a column name into a
// warning, so the same verb finds it again. NetBox mode quotes none, and keeps
// the advice.
func valueFieldMissing(res *provider.Result, field string) string {
	quoted := fmt.Sprintf("%q", field)
	for _, w := range res.Warnings {
		if strings.Contains(w, quoted) {
			return w
		}
	}
	return fmt.Sprintf("value field %q not found in results — add it to Return fields", field)
}

// refuse is resultRefusal plus the datasource-level staleness rule, applied
// after it so the reader gets the most actionable reason first. An unparseable
// Max data age is itself a refusal naming the setting: silently treating it as
// "off" would be the one wrong direction. The alert-table branch calls this
// for every consumer, so its preview refuses on staleness as the rule would.
func (d *Datasource) refuse(c consumer, res *provider.Result, noun string) string {
	if msg := resultRefusal(c, res, noun); msg != "" {
		return msg
	}
	return d.stalenessRefusal(c, res)
}

// refuseCount is refuse for the Count shape: degradation and staleness, never
// truncation (a count returns one row beside a total by design).
func (d *Datasource) refuseCount(c consumer, res *provider.Result) string {
	if !c.strict() {
		return ""
	}
	if msg := degradationError(c, res); msg != "" {
		return msg
	}
	return d.stalenessRefusal(c, res)
}

// stalenessRefusal applies Max data age, which exists in replica-cache mode
// alone (the editor shows it there alone): a value left behind by a mode
// switch must not refuse a NetBox-mode rule on a field it cannot see.
func (d *Datasource) stalenessRefusal(c consumer, res *provider.Result) string {
	if d.cfg.Mode != models.ModeReplicaCache {
		return ""
	}
	maxAge, err := d.cfg.MaxDataAgeDuration()
	if err != nil {
		return fmt.Sprintf("This datasource's Max data age (%q) is not a duration; fix it or clear it before this query can be evaluated.", d.cfg.MaxDataAge)
	}
	return stalenessError(c, res, maxAge, time.Now())
}

// scopeNeedsAFilter is the refusal of a NetBox scope with no effective filter.
// Its examples are filters the datasource's mode answers: a prefix (parent),
// the usual scope, in NetBox mode, and not in replica-cache mode, whose replica
// has no address-within-prefix filter and refuses it.
func scopeNeedsAFilter(mode models.ProviderMode) string {
	examples := "a prefix (parent), VRF or tenant"
	if mode == models.ModeReplicaCache {
		examples = "a VRF or a tenant"
	}
	return "A NetBox scope needs at least one filter with a value — " + examples +
		" — or it is the whole address table. A filter set to All ($__all) narrows nothing."
}

// allFilterValue is Grafana's own token for a variable's "All" option. A filter
// row whose value is exactly this means "do not filter on this field".
const allFilterValue = provider.AllValue

// dropAllFilters removes the filter rows whose value is "All".
//
// It is opt-in, by whoever writes the query. Grafana expands All into every
// option of the variable, which the provider turns into repeated NetBox
// parameters: on a few hundred sites, a URL long enough to be refused and a slow
// query, to say nothing. A dashboard author who knows the variable lists
// everything sets its Custom all value to this token and the row goes away
// instead. A caller with no variables to expand — a backend posting to
// /api/ds/query — sends it for the same reason.
//
// It is NOT inferred from a variable being set to All, because All does not
// always mean everything: for a chained variable ("sites in $region") or a
// hand-written list it means every option on offer, and dropping the row would
// silently widen the panel from that subset to the whole inventory.
//
// The operator is not consulted: All is the absence of a filter, whichever way
// the row would have compared. The token has to be the whole value. Grafana never
// produces it as one element of a list, so a list containing it is malformed,
// and that must not be what turns a filtered query into an unfiltered one.
func dropAllFilters(filters []provider.Filter) []provider.Filter {
	if filters == nil {
		return nil
	}
	out := make([]provider.Filter, 0, len(filters))
	for _, f := range filters {
		if strings.TrimSpace(f.Value) != allFilterValue {
			out = append(out, f)
		}
	}
	return out
}

// parseScope splits an annotation's interpolated scope on commas. A NetBox name
// can hold a comma, so one written \, is part of its value, as is a backslash
// written \\: the frontend escapes variable values so (scopeFormat), and a user
// can type them. A backslash before anything else stays as it is, so a name
// such as Gi0\1 reads as written. The whole value $__all is all: every object
// of the Scope type, the token dropAllFilters honours as no filter. A list
// holding $__all beside other values is malformed and stays a list of values:
// it must not widen the query.
func parseScope(raw string) (values []string, all bool) {
	if strings.TrimSpace(raw) == allFilterValue {
		return nil, true
	}
	var cur strings.Builder
	flush := func() {
		if v := strings.TrimSpace(cur.String()); v != "" {
			values = append(values, v)
		}
		cur.Reset()
	}
	// Byte by byte: a comma and a backslash are ASCII, never part of a UTF-8
	// sequence.
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '\\' && i+1 < len(raw) && (raw[i+1] == ',' || raw[i+1] == '\\'):
			cur.WriteByte(raw[i+1])
			i++
		case c == ',':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return values, false
}

// splitList parses a free-form list separated by commas, whitespace or newlines.
func splitList(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == '\r' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// healthErrorMessage maps an upstream error to a concise, user-facing message.
// viaProxy is whether the datasource goes through Grafana's secure socks proxy
// (see Datasource.viaProxy): a failure the proxy can cause then names it as the
// hop to check (see proxiedCause), because told only "the connection was
// refused" a reader checks NetBox and its URL, and on Grafana Cloud they cannot
// open the server log the message points to.
func healthErrorMessage(err error, viaProxy bool) string {
	// Status 0 means the provider classified something that was not an HTTP
	// refusal; there is no code to report, so fall through to the transport
	// message rather than printing "HTTP 0".
	// Detail first, and before the status check: a transport failure carries no
	// HTTP code but is exactly where the provider's own wording matters most —
	// the generic fallback below names NetBox, which is the wrong service when
	// a different backend is what could not be reached.
	if u := provider.Classify(err); u != nil {
		// Except a backend that could not be reached through the proxy: its
		// sentence assumes the request went straight from Grafana.
		if viaProxy && u.Unreachable != "" {
			return proxiedHealthMessage(err, u.Unreachable)
		}
		if d := boundedDetail(u); d != "" {
			return d
		}
	}
	if u := provider.Classify(err); u != nil && u.Status != 0 {
		switch u.Kind {
		case provider.ErrorKindAuth:
			return "Authentication failed (check API token)"
		case provider.ErrorKindIPNotAllowed:
			return ipNotAllowedMessage(viaProxy)
		case provider.ErrorKindNotFound:
			return "NetBox API not found at this URL (check the base URL)"
		}
		return fmt.Sprintf("NetBox returned HTTP %d", u.Status)
	}
	if !viaProxy {
		return "Cannot reach NetBox: " + transportCause(err) + ". Check the NetBox URL and that NetBox is reachable from Grafana; the Grafana server log has the full error."
	}
	return proxiedHealthMessage(err, "NetBox")
}

// proxiedHealthMessage is healthErrorMessage's sentence for a request to
// service, NetBox or the backend the provider named, that failed on the secure
// socks proxy's route.
func proxiedHealthMessage(err error, service string) string {
	cause, proxyAtFault := proxiedCauseFor(err, service)
	switch {
	case proxyAtFault && proxyNeverTried(cause):
		return "Cannot reach " + service + " through the secure socks proxy: " + cause + ". The Grafana server log has the full error."
	case proxyAtFault:
		return "Cannot reach " + service + " through the secure socks proxy: " + cause + ". Check that the proxy is running and can reach the " + service + " URL (on Grafana Cloud, the PDC agent of the selected network); the Grafana server log has the full error."
	}
	// Grafana never connects to the service on this route: the proxy resolves
	// and dials the URL, so whether Grafana could reach it is beside the point.
	return "Cannot reach " + service + ": " + cause + ". Check the " + service + " URL, which the proxy (on Grafana Cloud, the PDC agent) connects to; the Grafana server log has the full error."
}

// proxiedCauseFor is proxiedCause for a request to service: the timeout's
// advice names the service that was slow.
func proxiedCauseFor(err error, service string) (cause string, proxyAtFault bool) {
	cause, proxyAtFault = proxiedCause(err)
	if cause == causeTimeout {
		cause = strings.Replace(cause, "NetBox", service, 1)
	}
	return cause, proxyAtFault
}

// ipNotAllowedMessage says an IP allow list in front of NetBox refused the
// address the datasource connects from (provider.ErrorKindIPNotAllowed), for
// queries and Save & test alike. The token never reached NetBox, so it says
// which address to allow instead: through the secure socks proxy, NetBox sees
// the proxy's.
func ipNotAllowedMessage(viaProxy bool) string {
	if viaProxy {
		return "NetBox's IP allow list refused the address the secure socks proxy connects from (HTTP 403), so the API token wasn't checked. Add that address to the allow list; on Grafana Cloud, it's the address the PDC agent reaches NetBox from."
	}
	return "NetBox's IP allow list refused the address Grafana connects from (HTTP 403), so the API token wasn't checked. Add that address to the allow list; on Grafana Cloud, add the stack's outbound IP addresses."
}

// proxyNeverTried reports whether a cause stopped the request before the proxy
// tried to reach NetBox: its own TLS, or the credentials exchange. Their
// sentences say what to check; asking whether the proxy reaches the NetBox URL
// would send the reader to a hop it never tried.
func proxyNeverTried(cause string) bool {
	return cause == causeProxyTLS || cause == causeProxyAuth
}

// proxiedCause names why a request through the secure socks proxy failed, and
// whether the proxy is the hop to check. The SOCKS dialer wraps whatever fails
// before the tunnel to NetBox is up — reaching the proxy, its TLS, its
// replies, its credentials exchange — in a *net.OpError whose Op is
// "socks connect" (see proxyHop); past that, the proxy only relays bytes.
//
//   - A body that is not JSON, a redirect, NetBox's certificate and a plain
//     HTTP answer to https came back through a route that works, and a URL
//     with no scheme or a cancelled request never depended on it: naming the
//     proxy would send the reader to the one hop that did its job.
//   - TLS that fails on the proxy's own hop is the proxy's, and Skip TLS
//     verify does not govern it, so it gets a sentence of its own.
//   - A request that failed for no named reason is the proxy's only on its
//     hop, where a refused credentials exchange gets a sentence of its own.
//   - The rest name the proxy: a refusal or an unreachable host is the proxy's
//     reply, and net/http's timeout error no longer carries the dialer's, so
//     for a timeout, a reset or a closed connection the datasource's route
//     decides.
func proxiedCause(err error) (cause string, proxyAtFault bool) {
	cause = transportCause(err)
	switch cause {
	case causeNotJSON, causeRedirected, causeNoScheme, causeCancelled:
		return cause, false
	case causeCertificate, causeNoTLS:
		if proxyHop(err) {
			return causeProxyTLS, true
		}
		return cause, false
	case causeFailed:
		switch {
		case !proxyHop(err):
			return cause, false
		case socksCredentialsRefused(err):
			return causeProxyAuth, true
		}
		return cause, true
	}
	return cause, true
}

// socksCredentialsRefused reports whether a failure on the proxy's hop is the
// SOCKS client's word that the credentials exchange failed
// (golang.org/x/net/internal/socks): the proxy refused them, accepts no method
// Grafana offers, or the username is empty, which the client refuses to send.
// It is asked only on the secure socks proxy's route: net/http's own SOCKS5
// client, for a socks5:// proxy in Grafana's environment, says the same words
// about credentials the datasource's settings do not hold.
func socksCredentialsRefused(err error) bool {
	words := strings.ToLower(innermost(err).Error())
	return strings.Contains(words, "username/password") || strings.Contains(words, "authentication method")
}

// innermost is the error at the end of err's chain: the cause itself, without
// the wrappers on the way in, which name the request.
func innermost(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// proxyHop reports whether err failed on the hop to the secure socks proxy,
// wherever its *net.OpError sits in the chain: an HTTP proxy from Grafana's
// environment wraps the dial in an OpError of its own, outside it.
func proxyHop(err error) bool {
	var op *net.OpError
	for e := err; errors.As(e, &op); e = op.Err {
		if strings.HasPrefix(op.Op, "socks ") {
			return true
		}
	}
	return false
}

// boundedDetail returns the provider's own sentence about a failure, bounded.
//
// Detail is provider-authored and never carries upstream response text (see
// provider.UpstreamError), but it is bounded here anyway on the same principle
// as every other echoed string: the caller cannot see who wrote it. Its bound
// is maxProviderDetail, not the one on a typed string: a provider's longest
// sentences run past that, and a cut takes the end, where the advice is.
func boundedDetail(u *provider.UpstreamError) string {
	return boundTo(strings.TrimSpace(u.Detail), maxProviderDetail)
}

// maxUpstreamDetail bounds a user-supplied string echoed in a user-facing
// error (an object type name), so a long one doesn't bury the rest of the
// Grafana toast.
const maxUpstreamDetail = 300

// maxProviderDetail bounds a provider's own sentence about a failure: room
// for the longest replica-cache refusal (about 400 bytes with the field it
// names) and then some, while still cutting a runaway one.
const maxProviderDetail = 1000

// boundDetail cuts a user-supplied string for a user-facing error to
// maxUpstreamDetail bytes, and marks the cut.
func boundDetail(s string) string {
	return boundTo(s, maxUpstreamDetail)
}

// boundTo cuts s to limit bytes and marks the cut. The cut steps back to a
// character's first byte, so a non-ASCII name isn't split into an escape.
func boundTo(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// transportCause names why a request never got an answer, in words that carry
// no address, port, path or raw error text.
//
// The raw error is the operator's to read: it goes to the Grafana server log
// in full on every path that calls this (queryErrorResponse, CheckHealth). It
// is not something a panel toast or Save & test should print to every viewer,
// and the plugin catalogue review said so — a transport error such as
// `dial tcp 172.20.0.6:9999: connect: connection refused` names the host and
// port NetBox listens on to anyone who can open the dashboard.
//
// So the cause is a CATEGORY, decided from the error's type where Go gives it
// one (DNS, refused, timeout, certificate, unreadable body) and from its words
// for a plain-string error a client layer wrapped; either way only this
// function's own sentences are emitted. Each sentence says what the reader
// can act on: the URL, the timeout, the TLS setting.
func transportCause(err error) string {
	if err == nil {
		return ""
	}
	var (
		dnsErr  *net.DNSError
		netErr  net.Error
		hdrErr  tls.RecordHeaderError
		verErr  *tls.CertificateVerificationError
		unkErr  x509.UnknownAuthorityError
		hostErr x509.HostnameError
		certErr x509.CertificateInvalidError
		synErr  *json.SyntaxError
		typeErr *json.UnmarshalTypeError
	)
	// Structured causes first, the more specific type before the more generic
	// one, and a timeout before anything a timeout can also be: a resolver
	// that never answers is a *net.DNSError and a stalled TLS handshake says
	// "TLS handshake", but both implement net.Error with Timeout() true, and
	// "timed out" is the sentence the reader can act on.
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return causeTimeout
	case errors.As(err, &dnsErr):
		return causeUnresolved
	case errors.As(err, &verErr) || errors.As(err, &unkErr) || errors.As(err, &hostErr) || errors.As(err, &certErr):
		return causeCertificate
	case errors.As(err, &hdrErr):
		return causeNoTLS
	case errors.Is(err, context.Canceled):
		return causeCancelled
	case errors.Is(err, syscall.ECONNREFUSED):
		return causeRefused
	case errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH):
		return causeUnreachable
	case errors.Is(err, syscall.ECONNRESET):
		return causeReset
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		// Raised while READING a body whose connection closed early (the client
		// wraps it as "read body …"), before any decoding: a transport failure,
		// not a response in the wrong shape.
		return causeClosed
	case errors.As(err, &synErr) || errors.As(err, &typeErr):
		return causeNotJSON
	}
	// Words, for an error that carried no structure — a plain string a client
	// layer wrapped — and only the words of the INNERMOST cause: every wrapper
	// on the way in (a url.Error's request line, the client's "read body
	// <url>: …") names the request, and a filter value in it would pick the
	// category. Same order as above, for the same reason.
	words := strings.ToLower(innermost(err).Error())
	has := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(words, sub) {
				return true
			}
		}
		return false
	}
	switch {
	// The NetBox provider's own refusals, matched first: their words are this
	// plugin's, and say what to fix.
	case has("outside the configured netbox url"):
		return causeRedirected
	case has("not an absolute http(s) url", "unsupported protocol scheme"):
		return causeNoScheme
	case has("no such host", "server misbehaving"):
		return causeUnresolved
	case has("certificate"):
		return causeCertificate
	case has("timeout", "timed out", "deadline exceeded"):
		return causeTimeout
	case has("tls handshake", "http response to https"):
		return causeNoTLS
	case has("connection refused"):
		return causeRefused
	case has("unreachable", "no route to host"): // EHOSTUNREACH's own words
		return causeUnreachable
	case has("connection reset"):
		return causeReset
	case has("unexpected eof", "closed"):
		return causeClosed
	case has("json"):
		return causeNotJSON
	}
	return causeFailed
}

// The sentences transportCause emits, each saying what the reader can act on.
const (
	causeUnresolved  = "the hostname could not be resolved"
	causeCertificate = "the TLS certificate could not be verified (Skip TLS verify accepts self-signed certificates)"
	causeTimeout     = "the request timed out (raise Timeout in the datasource settings if NetBox is slow)"
	causeNoTLS       = "the server did not answer with TLS (check the URL scheme)"
	causeRefused     = "the connection was refused"
	causeUnreachable = "the host is unreachable"
	causeReset       = "the connection was reset"
	causeClosed      = "the connection closed before the response was complete"
	causeNotJSON     = "the response could not be read as JSON (is this the NetBox base URL, not a proxy or login page?)"
	causeRedirected  = "NetBox redirected to an address other than the configured URL, which the API token is not sent to (check the URL's scheme and host)"
	causeNoScheme    = "the URL has no scheme (start it with https or http)"
	causeCancelled   = "the request was cancelled"
	causeFailed      = "the request failed"
	// The two causes only the hop to the secure socks proxy has. Grafana's
	// configuration sets that hop's TLS, not the datasource's; the
	// datasource's settings carry its credentials.
	causeProxyTLS  = "the TLS connection to the proxy failed (its certificates are set in Grafana's secure_socks_datasource_proxy configuration, not in the datasource)"
	causeProxyAuth = "the proxy did not accept the datasource's credentials (check secureSocksProxyUsername and secureSocksProxyPassword; on Grafana Cloud, the username is the PDC network's ID)"
)

// queryErrorMessage maps an upstream error to a concise, user-facing message so
// raw NetBox API errors (500/405/etc.) and exception bodies aren't surfaced to
// the user. The raw error is logged separately (sanitized) for operators.
// viaProxy names the secure socks proxy in a transport failure, as
// healthErrorMessage does.
func queryErrorMessage(err error, viaProxy bool) string {
	if u := provider.Classify(err); u != nil {
		// A provider-authored sentence wins wherever one exists. The wording
		// below says "NetBox" and points at the NetBox URL and API token, which
		// is wrong for a datasource reading from a different backend: it sends
		// the reader to settings that mode does not even use. Only the provider
		// knows which credential its failure is about.
		//
		// That includes the unknown-object-type case, which used to be excepted:
		// the sentence below names the annotation format app_label.model, and a
		// backend addressing types as plural slash paths would send the reader
		// to a correction that fails again. The exception is gone; the NetBox
		// provider sets no Detail for this kind, so it still gets the wording
		// below.
		//
		// Except a backend that could not be reached through the proxy: its
		// sentence assumes the request went straight from Grafana.
		if viaProxy && u.Unreachable != "" {
			return proxiedQueryMessage(err, u.Unreachable)
		}
		if d := boundedDetail(u); d != "" {
			return d
		}
		switch u.Kind {
		// An object type the upstream does not know is the USER's input, not an
		// upstream failure, and it is the one error here the reader can act on.
		// Unclassified it fell through into the transport message below, which
		// reported a typo in the annotation editor as "Couldn't reach NetBox:
		// unknown NetBox object type …" — an accusation against the network for a
		// misspelled field.
		case provider.ErrorKindUnknownObjectType:
			// Bounded like every other echoed string here: the type is free text
			// from the editor and lands in the same toast. A query's type comes
			// with no count (KnownTypes): NetBox's API index doesn't list it, and
			// the editor's list is where the reader picks another. The branch
			// variable matches this message for the branch list
			// (metricFindQuery in src/datasource.ts).
			if u.KnownTypes == 0 {
				return fmt.Sprintf("NetBox has no object type %q: its API doesn't list it. Pick one from the Object type list.", boundDetail(u.ObjectType))
			}
			return fmt.Sprintf("NetBox has no object type %q — it isn't one of the %d types this instance reports. Annotations filter by app_label.model, singular (e.g. dcim.device, ipam.ipaddress).",
				boundDetail(u.ObjectType), u.KnownTypes)
		// A capability the backend does not have. The provider's own sentence is
		// preferred because only it can name what is missing and what to use
		// instead; it is provider-authored (never an upstream body) but bounded
		// here anyway, on the same principle as every other echoed string.
		case provider.ErrorKindUnsupported:
			if d := boundedDetail(u); d != "" {
				return d
			}
			return "This query isn't supported by the backend this datasource is configured to use."
		case provider.ErrorKindNotListable:
			return "This object type can't be queried — the NetBox endpoint doesn't support listing (HTTP 405). It may be an action endpoint, not a queryable collection."
		case provider.ErrorKindInvalidBranch:
			// NetBox takes a schema id only, and a name is turned into one by
			// reading its branch list: without the token's permission to read
			// it, a real branch's name fails too, so the message can't say the
			// branch is wrong.
			if u.BranchListForbidden {
				return "NetBox didn't accept that branch, and the datasource's API token can't read NetBox's branch list, so a branch name can't be turned into its schema id or checked. Use the branch's schema id, or give the token's user view permission on branches."
			}
			return "NetBox didn't recognize that branch. Check the branch name or schema id against the branch list."
		case provider.ErrorKindBadRequest:
			return "NetBox rejected this query (HTTP 400). Check the filters and try again."
		case provider.ErrorKindAuth:
			return "Authentication failed (check the API token)."
		case provider.ErrorKindIPNotAllowed:
			return ipNotAllowedMessage(viaProxy)
		case provider.ErrorKindNotFound:
			if u.APIMissing {
				return "There's no NetBox API at the datasource's URL: its API root answered HTTP 404. Check the URL in the datasource settings."
			}
			return "This object type was not found in NetBox (HTTP 404)."
		case provider.ErrorKindNotOrderable:
			return "NetBox couldn't list this object type — the endpoint doesn't support pagination (HTTP 500). This model may not be queryable."
		case provider.ErrorKindIDFilterIgnored:
			return "NetBox didn't apply the id filter to this object type, so this query can't filter by id. Filter on another field."
		case provider.ErrorKindTooManyIDs:
			return fmt.Sprintf("This query filters on %s ids, more than the %s one query reads. Filter on fewer ids, or on another field.",
				thousands(u.IDs), thousands(u.MaxIDs))
		case provider.ErrorKindUnknownFilter:
			return fmt.Sprintf("NetBox has no filter %q on %s. It would ignore it and return the rows the filter was meant to leave out. Check the field name and operator.",
				boundDetail(u.Filter), boundDetail(u.ObjectType))
		case provider.ErrorKindNotABoolean:
			return fmt.Sprintf("NetBox reads %q on %s as a single true or false. It would ignore any other value, and all but the last of several, so the query wouldn't return the rows it asks for. Set it to true or to false; for a variable's All, give the variable a Custom all value of $__all, which drops the filter.",
				boundDetail(u.Filter), boundDetail(u.ObjectType))
		case provider.ErrorKindIgnoredValue:
			return fmt.Sprintf("NetBox would ignore %q on %s with this value: it has no such filter, or reads it only as a single true or false. It would return the rows the filter was meant to leave out. Check the field name and the value.",
				boundDetail(u.Filter), boundDetail(u.ObjectType))
		case provider.ErrorKindRefusedValue:
			return fmt.Sprintf("NetBox refused the value of %q on %s (HTTP 400). Check that filter's value and try again.",
				boundDetail(u.Filter), boundDetail(u.ObjectType))
		case provider.ErrorKindUncheckedFilter:
			// NetBox failing the check isn't helped by more time, so the advice
			// to raise Timeout is only for one it didn't answer in.
			if u.Status != 0 {
				return fmt.Sprintf("Couldn't check the filter %q on %s with NetBox, so the scope wasn't listed: a filter NetBox ignores would widen it to every address. NetBox, or a proxy in front of it, failed the check with HTTP %d.",
					boundDetail(u.Filter), boundDetail(u.ObjectType), u.Status)
			}
			return fmt.Sprintf("Couldn't check the filter %q on %s with NetBox, so the scope wasn't listed: a filter NetBox ignores would widen it to every address. NetBox didn't answer in time, or its answers couldn't settle it. Try again: an answer that comes late is kept. If NetBox is slow, raise Timeout in the datasource settings.",
				boundDetail(u.Filter), boundDetail(u.ObjectType))
		case provider.ErrorKindNotAFilter:
			return fmt.Sprintf("%q isn't a filter on %s: it pages or shapes NetBox's answer instead of choosing addresses, and here it would cost the scope some. Remove it from the scope's filters.",
				boundDetail(u.Filter), boundDetail(u.ObjectType))
		case provider.ErrorKindAnnotation:
			return annotationErrorMessage(u)
		}
		if u.Status != 0 {
			return fmt.Sprintf("NetBox returned HTTP %d for this object type.", u.Status)
		}
	}
	if !viaProxy {
		return "Couldn't reach NetBox: " + transportCause(err) + ". The Grafana server log has the full error."
	}
	return proxiedQueryMessage(err, "NetBox")
}

// proxiedQueryMessage is queryErrorMessage's sentence for a request to
// service, NetBox or the backend the provider named, that failed on the secure
// socks proxy's route.
func proxiedQueryMessage(err error, service string) string {
	cause, proxyAtFault := proxiedCauseFor(err, service)
	switch {
	case proxyAtFault && proxyNeverTried(cause):
		return "Couldn't reach " + service + " through the secure socks proxy: " + cause + ". The Grafana server log has the full error."
	case proxyAtFault:
		return "Couldn't reach " + service + " through the secure socks proxy: " + cause + ". Check that the proxy is running and can reach " + service + " (on Grafana Cloud, the PDC agent); the Grafana server log has the full error."
	}
	return "Couldn't reach " + service + ": " + cause + ". The Grafana server log has the full error."
}

// annotationErrorMessage says what to change in an annotation query the provider
// refused (provider.ErrorKindAnnotation).
func annotationErrorMessage(u *provider.UpstreamError) string {
	// Bounded like the object type above: the value is free text from the
	// annotation editor or a dashboard variable, and lands in the same toast.
	value := boundDetail(u.AnnotationValue)
	switch u.AnnotationReason {
	case provider.AnnotationReasonEmptyScope:
		return "The annotation's scope came out empty. Is its variable empty?"
	case provider.AnnotationReasonEmptyScopeType:
		return "The annotation's Scope type came out empty. Is its variable empty?"
	case provider.AnnotationReasonScopeTypeNotOne:
		return fmt.Sprintf("Scope type takes one object type, not %q. Give its variable a single value.", value)
	case provider.AnnotationReasonNoMatch:
		return fmt.Sprintf("No NetBox object named %q for this annotation's scope. Check the name, or match by ID.", value)
	case provider.AnnotationReasonTooManyMatches:
		return fmt.Sprintf("%q matches more than %d NetBox objects. Names like interface names repeat across devices: give the variable ids and set Match by to ID.", value, netbox.MaxNameMatches)
	case provider.AnnotationReasonNotAnID:
		return fmt.Sprintf("%q isn't a NetBox id. Set Match by to Name, or give the variable ids.", value)
	case provider.AnnotationReasonNoNameFilter:
		return "This object type can't be looked up by name. Set Match by to ID."
	case provider.AnnotationReasonNoEndpoint:
		return "This NetBox doesn't say where this object type lives, so it can't be looked up by name. Set Match by to ID."
	case provider.AnnotationReasonTooManyObjects:
		// A name lookup that stopped once past the limit knows only that much.
		covers := fmt.Sprint(u.AnnotationCount)
		if u.AnnotationCount == provider.CountPastLimit {
			covers = fmt.Sprintf("more than %d", netbox.MaxScopeObjects)
		}
		return fmt.Sprintf("The scope covers %s objects; the limit is %d. Narrow the variable's selection. To follow every object of the Scope type in NetBox, give the All option the custom value $__all.", covers, netbox.MaxScopeObjects)
	case provider.AnnotationReasonUnknownField:
		return fmt.Sprintf("%q isn't a field of any NetBox object type. Custom fields are written cf_<name>.", value)
	case provider.AnnotationReasonUnknownCustomField:
		return fmt.Sprintf("%q isn't a custom field on this NetBox. Check the name after cf_.", value)
	case provider.AnnotationReasonUnknownAction:
		return fmt.Sprintf("%q isn't a change action. Use create, update or delete.", value)
	case provider.AnnotationReasonUntrackedField:
		return fmt.Sprintf("%q isn't compared between changes, so it can't filter them. Pick another field.", value)
	case provider.AnnotationReasonObjectTypesUnreadable:
		return "NetBox's object-type list couldn't be read, and it's needed to find related changes. Check that the token can read object types."
	case provider.AnnotationReasonTooManyChildren:
		return fmt.Sprintf("This scope has more than %s interfaces or cables to follow. Narrow the scope, or turn off Include descendants.", thousands(netbox.ChildListCapRows))
	case provider.AnnotationReasonDescendantTypesUnreadable:
		return "NetBox's object-type list couldn't be read. If this keeps happening, turn off Include descendants."
	case provider.AnnotationReasonDescendantsForbidden:
		return "The API token can't read this scope's objects, interfaces or cables. Let the token view them, or turn off Include descendants."
	case provider.AnnotationReasonDescendantsSlow:
		return fmt.Sprintf("Reading what's attached took longer than %d s. Narrow the range, or turn off Include descendants on a busy NetBox.", u.AnnotationCount)
	}
	return "NetBox can't answer this annotation query as configured. Check its scope and filters."
}

// descendantsErrorText is the warning marker's text for a failed descendants
// read.
func descendantsErrorText(err error, viaProxy bool) string {
	return warningText("Changes to what's attached weren't read.", "Include descendants", err, viaProxy)
}

// journalErrorText is the warning marker's text for a failed journal read: a
// refused or slow journal says why and what to do, any other failure says what
// NetBox answered.
func journalErrorText(err error, viaProxy bool) string {
	if u := provider.Classify(err); u != nil && u.Kind == provider.ErrorKindAnnotation {
		switch u.AnnotationReason {
		case provider.AnnotationReasonJournalForbidden:
			return "Journal entries weren't read: the API token can't read them. Let the token view journal entries, or turn off Journal entries."
		case provider.AnnotationReasonJournalSlow:
			return fmt.Sprintf("Journal entries weren't read: reading them took longer than %d s. Narrow the range, or turn off Journal entries on a busy NetBox.", u.AnnotationCount)
		}
	}
	return warningText("Journal entries weren't read.", "Journal entries", err, viaProxy)
}

// warningText says what wasn't read, and why. The messages for an annotation
// refusal already say what to do, so only other failures get the hint to turn
// off the switch that asked for the read.
func warningText(what, option string, err error, viaProxy bool) string {
	text := what + " " + queryErrorMessage(err, viaProxy)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindAnnotation {
		text += " If this keeps happening, turn off " + option + "."
	}
	return text
}

// queryErrorResponse logs the raw upstream error (sanitized) and returns a data
// response carrying only the user-facing mapped message.
func (d *Datasource) queryErrorResponse(err error) backend.DataResponse {
	log.DefaultLogger.Warn("netbox query error", "detail", sanitizeLog(err.Error()))
	return backend.ErrDataResponse(queryErrorStatus(err), queryErrorMessage(err, d.viaProxy))
}

// queryErrorStatus says whose fault the failure is. Everything upstream —
// a NetBox 500, an unreachable host — stays StatusInternal, which is the honest
// "our side broke, try again". A query that could never have worked as written
// is a bad request, and saying otherwise tells the reader to retry something
// only they can fix: one the plugin refuses, one NetBox refuses naming one of
// the query's filters (an id of "abc"), or a branch NetBox's branch list says
// it doesn't have, or one refused while the token can't read that list: only
// a schema id can work then, or a token that may read it. A 400 naming none (a
// proxy's page) may not be the query's, so it stays StatusInternal, as does a
// refused branch the list couldn't confirm missing: a real branch's name goes
// untranslated when the list couldn't be read, and a retry may read it.
// object-types-unreadable is an annotation refusal, but of a
// read that failed upstream, often in passing, so it is StatusInternal too.
func queryErrorStatus(err error) backend.Status {
	// A refusal belongs with the settled facts about what was asked for:
	// whether the upstream refused a filter's value or the backend can't
	// express the filter, the query is what has to change, and no retry will
	// help. So does a capability the backend lacks, an object type the replica
	// doesn't carry, or a branch NetBox's branch list says it doesn't have, or
	// one refused while the token can't read that list.
	if u := provider.Classify(err); u != nil {
		switch {
		case u.Kind == provider.ErrorKindAnnotation && u.AnnotationReason == provider.AnnotationReasonObjectTypesUnreadable:
			return backend.StatusInternal
		case u.Kind == provider.ErrorKindUnknownObjectType, u.Kind == provider.ErrorKindAnnotation,
			u.Kind == provider.ErrorKindUnsupported, u.Kind == provider.ErrorKindNotReplicated,
			u.Kind == provider.ErrorKindIDFilterIgnored, u.Kind == provider.ErrorKindTooManyIDs,
			u.Kind == provider.ErrorKindUnknownFilter, u.Kind == provider.ErrorKindNotAFilter,
			u.Kind == provider.ErrorKindNotABoolean, u.Kind == provider.ErrorKindIgnoredValue,
			u.Kind == provider.ErrorKindRefusedValue, u.Kind == provider.ErrorKindInvalidBranch && (u.BranchMissing || u.BranchListForbidden):
			return backend.StatusBadRequest
		}
	}
	return backend.StatusInternal
}
