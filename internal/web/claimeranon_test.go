package web

import (
	"net/url"
	"strings"
	"testing"
)

// Claimers are anonymous to each other. Someone browsing a third person's list
// sees that an item is claimed or bought, and any note left on it, but not who
// holds the claim. Only the admin reconciliation report names claimers.
//
// The stranger in the harness can view the list (it is shared with all users)
// and holds no claims, so they are exactly the third person this protects
// against. Driving it from the route table, as the owner-blindness test does,
// covers a new page the day it is added.
func TestClaimerNameHiddenFromOtherViewersAcrossAllRoutes(t *testing.T) {
	routes := walkRoutes(t)
	if len(routes) < 15 {
		t.Fatalf("route walk found only %d routes; the walk is probably broken", len(routes))
	}

	for _, rt := range routes {
		rt := rt
		t.Run(rt.method+" "+rt.pattern, func(t *testing.T) {
			h := newHarnessOpt(t, false, withBarcode)
			h.addClaims()

			target := h.fill(rt.pattern)
			body := h.request(rt.method, target, h.strangerSession, url.Values{}).Body.String()
			if strings.Contains(body, canaryClaimer) {
				t.Errorf("response for %s %s names the claimer to another viewer", rt.method, target)
			}
		})
	}
}

// TestOtherViewerStillSeesClaimState keeps the test above honest: without it,
// deleting the claim list from the card would pass it too.
func TestOtherViewerStillSeesClaimState(t *testing.T) {
	h := newHarness(t)
	h.addClaims()

	body := h.get("/lists/"+h.list.ID, h.strangerSession).Body.String()
	for _, want := range []string{"Someone", ">bought<", ">claimed<", canaryNote} {
		if !strings.Contains(body, want) {
			t.Errorf("another viewer's list view is missing %q", want)
		}
	}
	if strings.Contains(body, "Release") {
		t.Error("another viewer is offered the claimer's Release control")
	}

	// The claimer still recognizes their own claims.
	mine := h.get("/lists/"+h.list.ID, h.claimerSession).Body.String()
	if !strings.Contains(mine, `<span class="you">You</span>`) {
		t.Error("the claimer's own claims are no longer marked as theirs")
	}
}

// The admin half of the rule — the reconciliation report still names who holds
// each claim — is covered by TestReportShowsOwnListOnceIncluded and
// TestReportOnSomeoneElsesListNeedsNoToggle in audit_test.go.
