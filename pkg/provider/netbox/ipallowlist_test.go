package netbox

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// The answer the edge in front of a NetBox Cloud NetBox gives an address that
// isn't on the NetBox's IP allow list. The request never reaches NetBox.
const ipNotAllowedBody = `{"error":"Access denied","reason":"IP not in allow list"}`

// A 403 is NetBox refusing the token only when NetBox sent it. The edge's
// refusal of the address is told apart by its body; NetBox's own 403s, and
// the edge's other refusals, stay a refused credential.
func TestClassification_AnAllowListRefusalIsNotTheToken(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   provider.ErrorKind
	}{
		{"the edge refuses the address", 403, ipNotAllowedBody, provider.ErrorKindIPNotAllowed},
		{"keys in another order", 403, `{"reason":"IP not in allow list","error":"Access denied"}`, provider.ErrorKindIPNotAllowed},
		{"NetBox refuses the token", 403, `{"detail":"Invalid token"}`, provider.ErrorKindAuth},
		{"NetBox refuses a permission", 403, permissionDeniedBody, provider.ErrorKindAuth},
		// The edge's check failing, or no address to check: adding an address
		// wouldn't help.
		{"the edge's check fails", 403, `{"error":"Access denied","reason":"ACL check failed"}`, provider.ErrorKindAuth},
		{"another reason", 403, `{"error":"Forbidden","reason":"IP not in allow list"}`, provider.ErrorKindAuth},
		{"not JSON", 403, `<html>403 Forbidden</html>`, provider.ErrorKindAuth},
		{"a 401 with the same body", 401, ipNotAllowedBody, provider.ErrorKindAuth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &APIError{Status: tc.status, URL: "https://nb.example/api/status/", Body: tc.body}
			if got := e.Classification(); got.Kind != tc.want || got.Status != tc.status {
				t.Errorf("classified %+v, want kind %q, status %d", got, tc.want, tc.status)
			}
		})
	}
}

// edgeRefusing answers every request as the edge does for an address that
// isn't on the allow list.
func edgeRefusing(t *testing.T) *Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, ipNotAllowedBody)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "test-token", &http.Client{Timeout: 5 * time.Second})
}

// Save & test and a query get the edge's refusal classified as such, whatever
// request of theirs met it first.
func TestAllowListRefusal_ReachesHealthAndQueries(t *testing.T) {
	p := edgeRefusing(t)
	_, err := p.HealthCheck(context.Background())
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIPNotAllowed {
		t.Errorf("health check: classified %+v (%v), want the allow list's refusal", u, err)
	}
	_, err = p.Query(context.Background(), provider.QuerySpec{ObjectType: "dcim/devices"})
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIPNotAllowed {
		t.Errorf("query: classified %+v (%v), want the allow list's refusal", u, err)
	}
}

// The journal, Include descendants and the journal's authors read a 403 as
// the token lacking a permission. An allow list's refusal isn't one, so it
// keeps its own kind there too.
func TestAllowListRefusal_IsNotAMissingPermission(t *testing.T) {
	t.Run("journal", func(t *testing.T) {
		s := &journalServer{journalStatus: http.StatusForbidden, refuseBody: ipNotAllowedBody}
		changes, err := s.start(t).Changes(context.Background(), journalSpec())
		if err != nil {
			t.Fatalf("Changes: %v", err)
		}
		if u := provider.Classify(journalError(t, changes).Err); u == nil || u.Kind != provider.ErrorKindIPNotAllowed {
			t.Errorf("journal error classified %+v, want the allow list's refusal", u)
		}
	})
	t.Run("descendants", func(t *testing.T) {
		s := newScopedChangeServer()
		s.listStatus = http.StatusForbidden
		s.listBody = ipNotAllowedBody
		spec := nameScope("leaf1")
		p, scope, kind, ids := membersSetup(t, s, spec)
		_, err := readMembers(p, spec, scope, kind, ids, true, true)
		if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIPNotAllowed {
			t.Errorf("descendants error %v classified %+v, want the allow list's refusal", err, u)
		}
	})
	t.Run("authors", func(t *testing.T) {
		if refused(&APIError{Status: http.StatusForbidden, Body: ipNotAllowedBody}) {
			t.Error("an allow list's refusal is remembered as the token refused")
		}
		if !refused(&APIError{Status: http.StatusForbidden, Body: `{"detail":"Invalid token"}`}) {
			t.Error("NetBox's own 403 isn't remembered as the token refused")
		}
	})
}

// An annotation scoped to a whole type ($__all) reads NetBox's object-type
// list first, and one that can't be read was "check that the token can read
// object types". Behind an allow list, the refusal is the query's error.
func TestAllowListRefusal_AnAnnotationOfAWholeType(t *testing.T) {
	spec := journalSpec()
	spec.ScopeType, spec.ScopeTypeSet, spec.ScopeAll = "dcim.device", true, true
	_, err := edgeRefusing(t).Changes(context.Background(), spec)
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIPNotAllowed {
		t.Errorf("Changes: %v classified %+v, want the allow list's refusal", err, u)
	}
}

// A scope of some objects reads the map too, and carried on without it,
// reading by name, until a later read met the refusal or Include descendants
// marked the map unreadable. The refusal is the query's error at once.
func TestAllowListRefusal_AScopeOfSomeObjects(t *testing.T) {
	s := newScopedChangeServer(ch(1, 1, "dcim.device", 17))
	s.coreStatus, s.coreBody = http.StatusForbidden, ipNotAllowedBody
	_, err := s.start(t).Changes(context.Background(), withDescendants(idScope("17")))
	if u := provider.Classify(err); u == nil || u.Kind != provider.ErrorKindIPNotAllowed {
		t.Errorf("Changes: %v classified %+v, want the allow list's refusal", err, u)
	}
}
