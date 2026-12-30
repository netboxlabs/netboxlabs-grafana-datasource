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
