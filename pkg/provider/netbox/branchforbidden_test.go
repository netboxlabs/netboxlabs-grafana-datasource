package netbox

import (
	"net/http"
	"testing"
	"time"

	"github.com/netboxlabs/netboxlabs-grafana-datasource/pkg/provider"
)

// NetBox's answer to a token whose user may not view branches.
const permissionDeniedBody = `{"detail":"You do not have permission to perform this action."}`

// A token whose user can't view NetBox's branches has the branch list
// refused. A name then can't be turned into its schema id, the only form
// NetBox takes, nor a refusal checked against the list. So a branch NetBox
// refuses says that, real or not: it was a 500 on every query, naming a real
// branch unknown. A schema id needs no list and works.
func TestBranchListForbidden_ARefusedBranchSaysSo(t *testing.T) {
	s := &branchServer{}
	s.list.Store(oneBranch)
	s.listStatus.Store(http.StatusForbidden)
	s.listBody.Store(permissionDeniedBody)
	c := s.start(t)
	for _, branch := range []string{"one", "nope"} {
		u := provider.Classify(c.readDevices(branch))
		if u == nil || u.Kind != provider.ErrorKindInvalidBranch || !u.BranchListForbidden || u.BranchMissing {
			t.Errorf("%s: classified %+v, want an invalid branch, the list forbidden", branch, u)
		}
	}
	if err := c.readDevices("aaaa1111"); err != nil {
		t.Errorf("by schema id: %v, want its rows", err)
	}
	// Like any read that failed, it isn't tried again on each refusal.
	if n := s.listReads.Load(); n != 1 {
		t.Errorf("branch list read %d times, want once", n)
	}
}

// NetBox refuses an invalid token with 403 too, and a proxy may refuse the
// list itself: neither is a permission the token's user lacks, so the refusal
// stays unexplained, as when the list can't be read.
func TestBranchListForbidden_OnlyForAPermissionTheUserLacks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int32
		body   string
	}{
		{name: "an invalid token", status: http.StatusForbidden, body: `{"detail":"Invalid token"}`},
		{name: "no token", status: http.StatusForbidden, body: `{"detail":"Authentication credentials were not provided."}`},
		{name: "a proxy's page", status: http.StatusForbidden, body: `<html><body>Forbidden</body></html>`},
		{name: "a 401", status: http.StatusUnauthorized, body: permissionDeniedBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &branchServer{}
			s.list.Store(oneBranch)
			s.listStatus.Store(tc.status)
			s.listBody.Store(tc.body)
			u := provider.Classify(s.start(t).readDevices("one"))
			if u == nil || u.Kind != provider.ErrorKindInvalidBranch || u.BranchListForbidden || u.BranchMissing {
				t.Errorf("classified %+v, want an invalid branch, neither forbidden nor missing", u)
			}
		})
	}
}

// The latest read of the list decides. One that fails otherwise says nothing
// of the token, which may have been given the permission meanwhile, so a
// refused branch is unexplained again, and a retry may read the list. Once
// it is read, a refused branch is checked against it as any.
func TestBranchListForbidden_TheLatestReadDecides(t *testing.T) {
	s := &branchServer{}
	s.list.Store(oneBranch)
	s.listStatus.Store(http.StatusForbidden)
	s.listBody.Store(permissionDeniedBody)
	c := s.start(t)
	_ = c.readDevices("one")
	pastRetry := func() {
		c.branchMu.Lock()
		c.branchFailedAt = time.Now().Add(-2 * branchRetryTTL)
		c.branchExpiry = time.Now().Add(-time.Second)
		c.branchMu.Unlock()
	}

	pastRetry()
	s.listStatus.Store(http.StatusServiceUnavailable)
	if u := provider.Classify(c.readDevices("one")); u == nil || u.BranchListForbidden || u.BranchMissing {
		t.Errorf("after a 503: classified %+v, want neither forbidden nor missing", u)
	}

	pastRetry()
	s.listStatus.Store(0)
	if err := c.readDevices("one"); err != nil {
		t.Errorf("after the list was read: %v, want the name resolved", err)
	}
	if u := provider.Classify(c.readDevices("nope")); u == nil || !u.BranchMissing || u.BranchListForbidden {
		t.Errorf("after the list was read: classified %+v, want an invalid branch, missing", u)
	}
}
