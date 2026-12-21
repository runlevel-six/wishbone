package web

import (
	"context"
	"strings"
	"testing"

	"wishbone/internal/model"
)

// The claim filter ("show") is built entirely out of claim state, so it ships
// for buyers only. The owner half is guarded by claimCanaries ("claim-filter")
// and by TestOwnerResponsesUnchangedByClaims, which requests the owner's list
// under every show value. The tests here are the other half: proof that the
// thing those tests guard against actually exists for a buyer, and that each
// bucket includes and excludes what it should.

const (
	filterPartly    = "Partly claimed kettle"
	filterUntouched = "Untouched teapot"
	filterFull      = "Fully claimed mug"
	filterGone      = "Removed saucer"
)

// filterList builds a list owned by the seeded owner with one item in every
// state a filter has to sort out:
//
//	partly:    wants 3, the stranger claimed 1
//	untouched: wants 1, nobody claimed it
//	full:      wants 1, the claimer claimed it
//	gone:      wants 1, the claimer claimed it, then the owner removed it
func filterList(t *testing.T, h *harness) *model.List {
	t.Helper()
	ctx := context.Background()
	l := h.mkList(h.owner.ID, "Kitchen")
	mk := func(title string, qty int) *model.Item {
		it := &model.Item{ListID: l.ID, Title: title, Quantity: qty}
		if err := h.st.CreateItem(ctx, it); err != nil {
			t.Fatalf("create %s: %v", title, err)
		}
		return it
	}
	partly := mk(filterPartly, 3)
	mk(filterUntouched, 1)
	full := mk(filterFull, 1)
	gone := mk(filterGone, 1)

	claim := func(it *model.Item, u *model.User) {
		if _, err := h.st.CreateClaim(ctx, it.ID, u.ID, 1, nil); err != nil {
			t.Fatalf("claim %s: %v", it.Title, err)
		}
	}
	claim(partly, h.stranger)
	claim(full, h.claimer)
	claim(gone, h.claimer)
	if err := h.st.DeleteItem(ctx, gone.ID); err != nil {
		t.Fatalf("remove %s: %v", gone.Title, err)
	}
	return l
}

func TestClaimFilterIsShownToABuyer(t *testing.T) {
	h := newHarness(t)
	l := filterList(t, h)

	body := h.get("/lists/"+l.ID, h.claimerSession).Body.String()
	if !strings.Contains(body, "claim-filter") {
		t.Fatal("a buyer's list page has no claim filter; the owner-blindness canary for it is vacuous")
	}
	for _, label := range []string{">All<", ">Available<", ">Claimed<", ">My claims<", `name="show"`} {
		if !strings.Contains(body, label) {
			t.Errorf("claim filter is missing %q", label)
		}
	}
	// Sort and filter travel in the same GET form.
	form := body[strings.Index(body, `class="sortbar"`):]
	form = form[:strings.Index(form, "</form>")]
	if !strings.Contains(form, `name="sort"`) || !strings.Contains(form, `name="show"`) {
		t.Error("sort and filter are not in the same form")
	}
}

func TestClaimFilterBuckets(t *testing.T) {
	h := newHarness(t)
	l := filterList(t, h)
	all := []string{filterPartly, filterUntouched, filterFull, filterGone}

	cases := []struct {
		name    string
		session string
		query   string
		want    []string
	}{
		{"all", h.claimerSession, "", all},
		{"available", h.claimerSession, "?show=available", []string{filterPartly, filterUntouched}},
		{"claimed", h.claimerSession, "?show=claimed", []string{filterFull, filterGone}},
		{"mine", h.claimerSession, "?show=mine", []string{filterFull, filterGone}},
		// The partly claimed item is the stranger's claim, so it is theirs.
		{"mine for the other claimer", h.strangerSession, "?show=mine", []string{filterPartly}},
		{"with a sort", h.claimerSession, "?sort=price-asc&show=available", []string{filterPartly, filterUntouched}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := h.get("/lists/"+l.ID+tc.query, tc.session).Body.String()
			wanted := map[string]bool{}
			for _, w := range tc.want {
				wanted[w] = true
			}
			for _, title := range all {
				// The stranger never claimed the removed item, so it is not
				// theirs to see under any filter.
				if tc.session == h.strangerSession && title == filterGone {
					continue
				}
				if got := strings.Contains(body, title); got != wanted[title] {
					t.Errorf("%s: %q shown = %v, want %v", tc.query, title, got, wanted[title])
				}
			}
		})
	}
}

// An absent, empty or unknown filter is All, and no filter touches the claim
// bar: Progress is computed from the unfiltered items.
func TestClaimFilterDefaultsAndLeavesTheBarAlone(t *testing.T) {
	h := newHarness(t)
	l := filterList(t, h)

	base := h.get("/lists/"+l.ID, h.claimerSession).Body.String()
	for _, q := range []string{"?show=", "?show=bogus", "?show=%27%3B+DROP+TABLE+claims"} {
		if got := h.get("/lists/"+l.ID+q, h.claimerSession).Body.String(); got != base {
			t.Errorf("%s does not render the same as no filter", q)
		}
	}

	bar := func(body string) string {
		i := strings.Index(body, `class="claim-bar"`)
		if i < 0 {
			t.Fatal("no claim bar on a buyer's page")
		}
		rest := body[i:]
		return rest[:strings.Index(rest, "</div>")]
	}
	want := bar(base)
	for _, q := range []string{"?show=available", "?show=claimed", "?show=mine"} {
		if got := bar(h.get("/lists/"+l.ID+q, h.claimerSession).Body.String()); got != want {
			t.Errorf("claim bar under %s = %q, want %q", q, got, want)
		}
	}
}

func TestClaimFilterNoMatchMessage(t *testing.T) {
	h := newHarness(t)
	// The seeded list has nothing claimed yet, so "claimed" matches nothing.
	body := h.get("/lists/"+h.list.ID+"?sort=price-desc&show=claimed", h.claimerSession).Body.String()
	if !strings.Contains(body, "Nothing on this list matches that filter.") {
		t.Fatal("no no-match message for an empty filter")
	}
	if !strings.Contains(body, `href="/lists/`+h.list.ID+`?sort=price-desc"`) {
		t.Error("no-match message does not link back to the same sort with the filter cleared")
	}
	if strings.Contains(body, "This list is empty right now.") {
		t.Error("a filter matching nothing is not an empty list")
	}
	if !strings.Contains(body, "claim-filter") {
		t.Error("the filter control vanished with its results; there is no way back")
	}
}
