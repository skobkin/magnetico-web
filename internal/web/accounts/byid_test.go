package accounts

import (
	"errors"
	"testing"
)

// The administrator section names accounts by id; the semantics are those of
// the operator CLI's name-based operations (web-v1 §4.7).
func TestOperationsByIDMatchThoseByName(t *testing.T) {
	t.Parallel()
	s, pool := newStore(t)
	ctx := tctx(t)
	u := mkUser(t, s, pool, "fay")
	api, _ := s.CreateAPIToken(ctx, u.ID, "", nil)
	addSession(t, pool, u.ID)
	addSession(t, pool, u.ID)
	before := tableDump(t, pool, u.ID)

	n, err := s.DisableByID(ctx, u.ID)
	if err != nil || n != 2 {
		t.Fatalf("DisableByID = %d, %v", n, err)
	}
	if _, err := s.AuthenticateAPIToken(ctx, api.Plaintext); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("token while disabled: %v", err)
	}
	if err := s.EnableByID(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if got := tableDump(t, pool, u.ID); got != before {
		t.Fatalf("disable and enable changed credential rows:\n%s\n%s", before, got)
	}

	link, err := s.IssuePasswordLinkByID(ctx, u.ID)
	if err != nil || link.Purpose != PurposeReset || !link.OwnerActive || link.Token == "" {
		t.Fatalf("link = %+v, %v", link, err)
	}
	if count(t, pool, `SELECT count(*) FROM magnetico_web.one_time_tokens WHERE user_id = $1 AND purpose = 'reset'`, u.ID) != 1 {
		t.Fatal("no reset link stored")
	}

	codes, err := s.CreateInvitesByID(ctx, u.ID, 3, nil)
	if err != nil || len(codes) != 3 {
		t.Fatalf("CreateInvitesByID = %d codes, %v", len(codes), err)
	}
	if _, err := s.CreateInvitesByID(ctx, u.ID, 1001, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("1001 invitations: %v", err)
	}

	for name, f := range map[string]func() error{
		"disable": func() error { _, err := s.DisableByID(ctx, 999999); return err },
		"enable":  func() error { return s.EnableByID(ctx, 999999) },
		"link":    func() error { _, err := s.IssuePasswordLinkByID(ctx, 999999); return err },
		"invites": func() error { _, err := s.CreateInvitesByID(ctx, 999999, 1, nil); return err },
		"api":     func() error { _, err := s.RevokeAPITokensByID(ctx, 999999); return err },
		"rss":     func() error { _, err := s.RevokeRSSTokensByID(ctx, 999999); return err },
		"unused":  func() error { _, err := s.RevokeUnusedInvitesByID(ctx, 999999); return err },
	} {
		if err := f(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s of an unknown id: %v, want ErrNotFound", name, err)
		}
	}
}

// Each credential type is revoked by its own action (§4.7.0).
func TestRevokingOneTokenTypeLeavesTheOtherAlone(t *testing.T) {
	t.Parallel()
	s, pool := newStore(t)
	ctx := tctx(t)
	u := mkUser(t, s, pool, "gil")
	api, _ := s.CreateAPIToken(ctx, u.ID, "", nil)
	rss, _ := s.CreateRSSToken(ctx, u.ID, "", nil)
	addSession(t, pool, u.ID)

	if n, err := s.RevokeAPITokensByID(ctx, u.ID); err != nil || n != 1 {
		t.Fatalf("RevokeAPITokensByID = %d, %v", n, err)
	}
	if _, err := s.AuthenticateAPIToken(ctx, api.Plaintext); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("API token after revocation: %v", err)
	}
	if _, err := s.AuthenticateRSSToken(ctx, rss.Plaintext); err != nil {
		t.Fatalf("RSS token after API revocation: %v", err)
	}
	api2, _ := s.CreateAPIToken(ctx, u.ID, "", nil)
	if n, err := s.RevokeRSSTokensByID(ctx, u.ID); err != nil || n != 1 {
		t.Fatalf("RevokeRSSTokensByID = %d, %v", n, err)
	}
	if _, err := s.AuthenticateRSSToken(ctx, rss.Plaintext); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("RSS token after revocation: %v", err)
	}
	if _, err := s.AuthenticateAPIToken(ctx, api2.Plaintext); err != nil {
		t.Fatalf("API token after RSS revocation: %v", err)
	}
	if sessions(t, pool, u.ID) != 1 {
		t.Fatal("token revocation touched sessions")
	}
	if n, err := s.RevokeAPITokensByID(ctx, u.ID); err != nil || n != 1 {
		t.Fatalf("second round = %d, %v", n, err)
	}
}

// Revoking the unused invitations never changes a used or already revoked one.
func TestRevokeUnusedInvites(t *testing.T) {
	t.Parallel()
	s, pool := newStore(t)
	ctx := tctx(t)
	u := mkUser(t, s, pool, "hal")
	other := mkUser(t, s, pool, "ivy")
	codes, err := s.CreateInvites(ctx, "hal", 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInvites(ctx, "ivy", 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RegisterWithInvite(ctx, RegisterParams{Code: codes[0], Username: "joe", Hash: testHash(t)}); err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `UPDATE magnetico_web.invites SET revoked_at = '2020-01-01' WHERE code = $1`, codes[1])

	if n, err := s.RevokeUnusedInvitesByID(ctx, u.ID); err != nil || n != 2 {
		t.Fatalf("RevokeUnusedInvitesByID = %d, %v", n, err)
	}
	if count(t, pool, `SELECT count(*) FROM magnetico_web.invites WHERE code = $1 AND revoked_at IS NULL AND used_by IS NOT NULL`, codes[0]) != 1 {
		t.Error("the used invitation changed")
	}
	if count(t, pool, `SELECT count(*) FROM magnetico_web.invites WHERE code = $1 AND revoked_at = '2020-01-01'`, codes[1]) != 1 {
		t.Error("the already revoked invitation lost its revoked_at")
	}
	if count(t, pool, `SELECT count(*) FROM magnetico_web.invites WHERE owner_id = $1 AND revoked_at IS NULL`, other.ID) != 1 {
		t.Error("another user's invitation was revoked")
	}
	if n, err := s.RevokeUnusedInvitesByID(ctx, u.ID); err != nil || n != 0 {
		t.Fatalf("second call = %d, %v", n, err)
	}
}
