package netbox

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// A custom field can be deleted while a rule's scope filters on it, and
// NetBox then ignores the filter: the scope would be every address. So a
// scope asks again about a custom-field filter NetBox applied, rather than
// take the kept answer, and refuses it on the first evaluation after the
// field is gone. Each of its lookups goes with the field.
func TestResolveScope_AsksAgainAboutACustomFieldDeletedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter provider.Filter
		gone   []string // the parameters NetBox stops applying
	}{
		{"text", provider.Filter{Field: "cf_owner_ref", Value: "acme"}, []string{"cf_owner_ref"}},
		{"negation", provider.Filter{Field: "cf_owner_", Operator: "n", Value: "acme"}, []string{"cf_owner_", "cf_owner___n"}},
		{"boolean", provider.Filter{Field: "cf_flag", Value: "true"}, []string{"cf_flag"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gone := &sync.Map{}
			p, c := scopeFake{gone: gone}.start(t)
			filters := []provider.Filter{tc.filter}
			if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
				t.Fatalf("err = %v, want the scope listed", err)
			}
			for _, k := range tc.gone {
				gone.Store(k, true)
			}
			_, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10)
			if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindUnknownFilter {
				t.Fatalf("err = %v, want the deleted field's filter refused as unknown", err)
			}
			if n := c.listings.Load(); n != 1 {
				t.Errorf("the listing ran %d times, want once, before the field was deleted", n)
			}
		})
	}
}

// Only a scope's custom-field filter NetBox applied is asked about again.
// One NetBox ignores stays refused on its kept answer, as a field created
// meanwhile is refused, which fails safe; a filter that isn't a custom field
// changes only with NetBox's version; and a table, a variable or a topology
// takes the kept answer as before.
func TestResolveScope_AsksAgainOnlyAboutACustomFieldItApplies(t *testing.T) {
	p, c := scopeFake{}.start(t)
	scope := func(f provider.Filter) error {
		_, err := p.ResolveScope(context.Background(), []provider.Filter{f}, []string{"ip"}, 10)
		return err
	}
	for _, tc := range []struct {
		name   string
		filter provider.Filter
		refuse bool
	}{
		{"a filter the schema doesn't list", provider.Filter{Field: "vrf_id", Value: "3"}, false},
		{"a custom field NetBox ignores", provider.Filter{Field: "cf_muted", Value: "x"}, true},
	} {
		_ = scope(tc.filter)
		asked := c.probes.Load()
		err := scope(tc.filter)
		if refused := provider.Classify(err) != nil; refused != tc.refuse {
			t.Fatalf("%s: err = %v, want refused %v", tc.name, err, tc.refuse)
		}
		if n := c.probes.Load() - asked; n != 0 {
			t.Errorf("%s: NetBox was asked %d more times, want the kept answer taken", tc.name, n)
		}
	}

	applied := provider.Filter{Field: "cf_owner_ref", Value: "acme"}
	if err := scope(applied); err != nil {
		t.Fatalf("err = %v, want the scope listed", err)
	}
	asked, listed := c.probes.Load(), c.listings.Load()
	if err := scope(applied); err != nil {
		t.Fatalf("err = %v, want the scope listed again", err)
	}
	if c.probes.Load() == asked {
		t.Error("NetBox wasn't asked again about the custom field, want the scope to ask")
	}
	if n := c.listings.Load() - listed; n != 1 {
		t.Errorf("the listing ran %d more times, want once", n)
	}

	asked = c.probes.Load()
	if _, err := p.Query(context.Background(), provider.QuerySpec{ObjectType: "ipam/ip-addresses", Filters: []provider.Filter{applied}}); err != nil {
		t.Fatalf("err = %v, want the table query listed", err)
	}
	if n := c.probes.Load() - asked; n != 0 {
		t.Errorf("the table query asked NetBox %d times, want the kept answer taken", n)
	}
}

// A NetBox slow to answer again doesn't hold the scope to its deadline: past
// namesWait the kept answer is taken, as the scope took it before it asked
// again, and the listing keeps its time.
func TestResolveScope_TakesTheKeptAnswerWhenNetBoxIsSlowToGiveItAgain(t *testing.T) {
	late := &atomic.Int64{}
	p, c := scopeFake{lateDelay: late}.start(t)
	p.namesWaitOverride = 50 * time.Millisecond
	filters := []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}}
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the scope listed", err)
	}
	late.Store(int64(time.Second))
	start := time.Now()
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the kept answer taken", err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("the scope took %v, want the kept answer taken past namesWait", took)
	}
	if n := c.listings.Load(); n != 2 {
		t.Errorf("the listing ran %d times, want twice", n)
	}
}

// NetBox failing to answer again takes the kept answer, and doesn't replace
// it: the next evaluation still has it to fall back on, rather than refusing
// a filter NetBox applied minutes ago as unchecked.
func TestResolveScope_AFailedRecheckKeepsTheAnswer(t *testing.T) {
	failing := &atomic.Bool{}
	p, c := scopeFake{failing: failing}.start(t)
	filters := []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}}
	if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
		t.Fatalf("err = %v, want the scope listed", err)
	}
	failing.Store(true)
	for i := range 2 {
		if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
			t.Fatalf("evaluation %d: err = %v, want the kept answer taken", i+2, err)
		}
	}
	if n := c.listings.Load(); n != 3 {
		t.Errorf("the listing ran %d times, want three", n)
	}
}

// Asked again while the address table is empty, NetBox's rows can't say
// (verdictOpen). That doesn't stand in for the answer kept: a boolean custom
// field would take any value meanwhile, and NetBox, dropping one it can't
// read, would list every address created before the listing. Nor does a
// table another check saw rows in minutes ago count as having them: the
// question asked again looks at the rows as they stand.
func TestResolveScope_AnEmptyTableKeepsTheKeptAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		warm bool // a check of another filter has seen rows in the table
	}{{"rows unseen", false}, {"rows seen by another check", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var empty atomic.Bool
			p, _ := scopeFake{empty: &empty}.start(t)
			scope := func(f provider.Filter) error {
				_, err := p.ResolveScope(context.Background(), []provider.Filter{f}, []string{"ip"}, 10)
				return err
			}
			if tc.warm {
				if err := scope(provider.Filter{Field: "cf_owner_ref", Value: "acme"}); err != nil {
					t.Fatalf("err = %v, want the scope listed", err)
				}
			}
			if err := scope(provider.Filter{Field: "cf_flag", Value: "true"}); err != nil {
				t.Fatalf("err = %v, want the scope listed", err)
			}
			empty.Store(true)
			for i := range 2 {
				if u := provider.Classify(scope(provider.Filter{Field: "cf_flag", Value: "1"})); u == nil || u.Kind != provider.ErrorKindNotABoolean {
					t.Fatalf("1 on an empty table, evaluation %d: classified %+v, want refused as not a boolean, as the kept answer says", i+1, u)
				}
			}
			if err := scope(provider.Filter{Field: "cf_flag", Value: "false"}); err != nil {
				t.Errorf("false on an empty table: err = %v, want the scope listed", err)
			}
		})
	}
}

// NetBox failing, or too slow, to answer again isn't asked on every
// evaluation: the kept answer is taken without asking for a while
// (schemaRetryTTL), as an answer NetBox couldn't give is kept that long, so a
// struggling NetBox gets one check a filter in that time, not one an
// evaluation. Past it, NetBox is asked again.
func TestResolveScope_ARecheckNetBoxCouldntAnswerBacksOff(t *testing.T) {
	failing := &atomic.Bool{}
	p, c := scopeFake{failing: failing}.start(t)
	filters := []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}}
	scope := func() {
		t.Helper()
		if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
			t.Fatalf("err = %v, want the scope listed", err)
		}
	}
	scope()
	failing.Store(true)
	asked := c.probes.Load()
	scope()
	if c.probes.Load() == asked {
		t.Fatal("NetBox wasn't asked again")
	}
	asked = c.probes.Load()
	scope()
	if n := c.probes.Load() - asked; n != 0 {
		t.Errorf("NetBox was asked %d more times right after it couldn't answer, want none", n)
	}
	// Past the back-off, NetBox is asked again.
	failing.Store(false)
	p.mu.Lock()
	for k, v := range p.ignoredParams {
		v.recheckAfter = time.Now().Add(-time.Second)
		p.ignoredParams[k] = v
	}
	p.mu.Unlock()
	scope()
	if c.probes.Load() == asked {
		t.Error("NetBox wasn't asked again past the back-off")
	}
}

// NetBox answering again, but later than a scope waits for it, backs off too:
// each evaluation would otherwise wait the whole namesWait for an answer it
// doesn't get in time, and take the one before. So does an answer the rows
// can't give (an empty table), which isn't kept.
func TestResolveScope_ASlowRecheckBacksOffToo(t *testing.T) {
	for _, tc := range []struct {
		name  string
		empty bool
	}{{"answered", false}, {"on an empty table", true}} {
		t.Run(tc.name, func(t *testing.T) {
			late := &atomic.Int64{}
			var empty atomic.Bool
			p, c := scopeFake{lateDelay: late, empty: &empty}.start(t)
			p.namesWaitOverride = 50 * time.Millisecond
			filters := []provider.Filter{{Field: "cf_owner_ref", Value: "acme"}}
			scope := func() time.Duration {
				t.Helper()
				start := time.Now()
				if _, err := p.ResolveScope(context.Background(), filters, []string{"ip"}, 10); err != nil {
					t.Fatalf("err = %v, want the scope listed", err)
				}
				return time.Since(start)
			}
			scope()
			late.Store(int64(100 * time.Millisecond))
			empty.Store(tc.empty)
			scope()
			// The recheck lands after the scope took the kept answer.
			for deadline := time.Now().Add(5 * time.Second); ; {
				p.mu.Lock()
				n := len(p.filterFlights)
				p.mu.Unlock()
				if n == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the recheck never landed")
				}
				time.Sleep(10 * time.Millisecond)
			}
			asked := c.probes.Load()
			if took := scope(); took >= 50*time.Millisecond {
				t.Errorf("the next scope took %v, want the kept answer taken without waiting", took)
			}
			if n := c.probes.Load() - asked; n != 0 {
				t.Errorf("NetBox was asked %d more times right after a slow answer, want none", n)
			}
		})
	}
}
