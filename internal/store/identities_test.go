package store_test

import (
	"context"
	"errors"
	"testing"

	"wishbone/internal/model"
)

const testIssuer = "https://auth.example.com"

func TestLinkIdentity(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	alice := mustUser(t, st, "alice")
	bob := mustUser(t, st, "bob")

	if err := st.LinkIdentity(ctx, testIssuer, "sub-a", alice.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
	got, err := st.UserByIdentity(ctx, testIssuer, "sub-a")
	if err != nil {
		t.Fatalf("UserByIdentity: %v", err)
	}
	if got.ID != alice.ID {
		t.Errorf("UserByIdentity = %s, want alice", got.Username)
	}
	if sub, err := st.IdentityForUser(ctx, alice.ID, testIssuer); err != nil || sub != "sub-a" {
		t.Errorf("IdentityForUser = %q, %v", sub, err)
	}

	// The same subject cannot be linked to a second account.
	if err := st.LinkIdentity(ctx, testIssuer, "sub-a", bob.ID); !errors.Is(err, model.ErrConflict) {
		t.Errorf("subject linked to another user: err = %v, want ErrConflict", err)
	}
	// An account has at most one link per issuer.
	if err := st.LinkIdentity(ctx, testIssuer, "sub-other", alice.ID); !errors.Is(err, model.ErrConflict) {
		t.Errorf("second link at the same issuer: err = %v, want ErrConflict", err)
	}
	// The same subject string at a different issuer is a different identity.
	if err := st.LinkIdentity(ctx, "https://other.example.com", "sub-a", bob.ID); err != nil {
		t.Errorf("same subject, other issuer: %v", err)
	}
}

func TestUserByIdentityNotFound(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	alice := mustUser(t, st, "alice")
	if _, err := st.UserByIdentity(ctx, testIssuer, "nobody"); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	if _, err := st.IdentityForUser(ctx, alice.ID, testIssuer); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("IdentityForUser err = %v, want ErrNotFound", err)
	}
}

func TestUnlinkIdentity(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	alice := mustUser(t, st, "alice")
	if err := st.LinkIdentity(ctx, testIssuer, "sub-a", alice.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := st.UnlinkIdentity(ctx, alice.ID, testIssuer); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	if _, err := st.UserByIdentity(ctx, testIssuer, "sub-a"); !errors.Is(err, model.ErrNotFound) {
		t.Errorf("after unlink: err = %v, want ErrNotFound", err)
	}
	// And the account can link again afterwards.
	if err := st.LinkIdentity(ctx, testIssuer, "sub-b", alice.ID); err != nil {
		t.Errorf("relink: %v", err)
	}
}

func TestDeletingAUserRemovesTheirIdentities(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	alice := mustUser(t, st, "alice")
	if err := st.LinkIdentity(ctx, testIssuer, "sub-a", alice.ID); err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx, `DELETE FROM users WHERE id = ?`, alice.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM user_identities`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("%d identities survived their user", n)
	}
}
