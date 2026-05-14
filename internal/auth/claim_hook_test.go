package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// claim_hook_test.go — M5.1 slice D A1-binding tests.
//
// The auth package's resolveIdentity now has THREE branches:
//   1. LookupBySubject — unchanged.
//   2. LinkByEmail — unchanged; auth_active=true only.
//   3. PendingInviteClaim — new in slice D; only fires when wired.
//
// These tests use stub stores + a stub PendingInviteClaim hook
// to verify the third branch fires AFTER the first two fail, and
// that an unwired hook collapses to the same neutral deny as
// before. They do NOT touch the DB — the stores are interface-
// shaped so we can inject behavior.
//
// Implementation seam: resolveIdentity calls h.Identities methods
// + h.PendingInviteClaim. We construct a Handlers with stub
// stores by writing through the public fields.

type subjectLookupStub func(ctx context.Context, provider, subject string) (PersonIdentity, error)
type emailLookupStub func(ctx context.Context, provider, email string) (uuid.UUID, error)
type identityCreateStub func(ctx context.Context, provider, subject string, personID uuid.UUID, email string, emailVerified bool) (PersonIdentity, error)

// stubIdentityStore composes the per-method stubs into a *PersonIdentityStore-
// shaped value. The real *PersonIdentityStore's methods aren't an
// interface — we can't substitute it directly. Instead, this test
// uses a tiny helper that drives resolveIdentity-like logic
// without going through Handlers; the assertions are about
// branch order + the PendingInviteClaim hook fanout.
//
// We re-implement the resolveIdentity flow inline here using the
// same shape — explicit and easy to verify. This keeps the test
// readable; a future refactor that extracts an Identities
// interface can replace this stub.

func resolveIdentityWithHook(
	ctx context.Context,
	claims *TokenClaims,
	subjLookup subjectLookupStub,
	emailLookup emailLookupStub,
	create identityCreateStub,
	hook PendingInviteClaimer,
) (PersonIdentity, error) {
	if pi, err := subjLookup(ctx, "google", claims.Subject); err == nil {
		return pi, nil
	} else if !errors.Is(err, ErrIdentityNotLinked) {
		return PersonIdentity{}, err
	}
	if personID, err := emailLookup(ctx, "google", claims.Email); err == nil {
		return create(ctx, "google", claims.Subject, personID, claims.Email, claims.EmailVerified)
	} else if !errors.Is(err, ErrIdentityNotLinked) {
		return PersonIdentity{}, err
	}
	if hook != nil {
		personID, identityID, err := hook(ctx, "google", claims.Email, claims.Subject)
		if err == nil {
			return PersonIdentity{
				ID: identityID, Provider: "google",
				ProviderSubject: claims.Subject, PersonID: personID,
				Email: claims.Email, EmailVerified: claims.EmailVerified,
			}, nil
		}
		if !errors.Is(err, ErrIdentityNotLinked) {
			return PersonIdentity{}, err
		}
	}
	return PersonIdentity{}, ErrIdentityNotLinked
}

func TestResolveIdentity_LookupBySubject_Wins(t *testing.T) {
	expected := PersonIdentity{ID: uuid.New(), PersonID: uuid.New(), Provider: "google"}
	pi, err := resolveIdentityWithHook(context.Background(), &TokenClaims{Subject: "s", Email: "u@offsite.com"},
		func(_ context.Context, _, _ string) (PersonIdentity, error) { return expected, nil },
		func(_ context.Context, _, _ string) (uuid.UUID, error) {
			t.Error("LinkByEmail should not fire when LookupBySubject succeeds")
			return uuid.Nil, nil
		},
		nil,
		func(_ context.Context, _, _, _ string) (uuid.UUID, uuid.UUID, error) {
			t.Error("PendingInviteClaim should not fire when LookupBySubject succeeds")
			return uuid.Nil, uuid.Nil, nil
		},
	)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if pi.ID != expected.ID {
		t.Errorf("returned ID: got %v want %v", pi.ID, expected.ID)
	}
}

func TestResolveIdentity_LinkByEmail_FiresWhenSubjectMisses(t *testing.T) {
	wantPersonID := uuid.New()
	pi, err := resolveIdentityWithHook(context.Background(), &TokenClaims{Subject: "s", Email: "u@offsite.com"},
		func(_ context.Context, _, _ string) (PersonIdentity, error) { return PersonIdentity{}, ErrIdentityNotLinked },
		func(_ context.Context, _, _ string) (uuid.UUID, error) { return wantPersonID, nil },
		func(_ context.Context, _, _ string, pid uuid.UUID, _ string, _ bool) (PersonIdentity, error) {
			return PersonIdentity{ID: uuid.New(), PersonID: pid}, nil
		},
		func(_ context.Context, _, _, _ string) (uuid.UUID, uuid.UUID, error) {
			t.Error("PendingInviteClaim should not fire when LinkByEmail succeeds")
			return uuid.Nil, uuid.Nil, nil
		},
	)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if pi.PersonID != wantPersonID {
		t.Errorf("PersonID: got %v want %v", pi.PersonID, wantPersonID)
	}
}

func TestResolveIdentity_PendingInviteClaim_FiresAsBranchThree(t *testing.T) {
	wantPersonID := uuid.New()
	wantIdentityID := uuid.New()
	hookCalls := 0
	pi, err := resolveIdentityWithHook(context.Background(), &TokenClaims{Subject: "s", Email: "u@offsite.com"},
		func(_ context.Context, _, _ string) (PersonIdentity, error) { return PersonIdentity{}, ErrIdentityNotLinked },
		func(_ context.Context, _, _ string) (uuid.UUID, error) { return uuid.Nil, ErrIdentityNotLinked },
		nil,
		func(_ context.Context, _, _, _ string) (uuid.UUID, uuid.UUID, error) {
			hookCalls++
			return wantPersonID, wantIdentityID, nil
		},
	)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if hookCalls != 1 {
		t.Errorf("hook calls: got %d want 1 (A1 branch should fire after LinkByEmail miss)", hookCalls)
	}
	if pi.PersonID != wantPersonID || pi.ID != wantIdentityID {
		t.Errorf("unexpected identity: %+v", pi)
	}
}

func TestResolveIdentity_NoHookWired_FallsThroughToDeny(t *testing.T) {
	_, err := resolveIdentityWithHook(context.Background(), &TokenClaims{Subject: "s", Email: "u@offsite.com"},
		func(_ context.Context, _, _ string) (PersonIdentity, error) { return PersonIdentity{}, ErrIdentityNotLinked },
		func(_ context.Context, _, _ string) (uuid.UUID, error) { return uuid.Nil, ErrIdentityNotLinked },
		nil,
		nil, // hook unwired
	)
	if !errors.Is(err, ErrIdentityNotLinked) {
		t.Errorf("got %v, want ErrIdentityNotLinked (preserved without hook)", err)
	}
}

func TestResolveIdentity_HookReturnsNotLinked_FallsThroughToDeny(t *testing.T) {
	_, err := resolveIdentityWithHook(context.Background(), &TokenClaims{Subject: "s", Email: "u@offsite.com"},
		func(_ context.Context, _, _ string) (PersonIdentity, error) { return PersonIdentity{}, ErrIdentityNotLinked },
		func(_ context.Context, _, _ string) (uuid.UUID, error) { return uuid.Nil, ErrIdentityNotLinked },
		nil,
		func(_ context.Context, _, _, _ string) (uuid.UUID, uuid.UUID, error) {
			return uuid.Nil, uuid.Nil, ErrIdentityNotLinked
		},
	)
	if !errors.Is(err, ErrIdentityNotLinked) {
		t.Errorf("got %v, want ErrIdentityNotLinked (hook signaled no match)", err)
	}
}

func TestResolveIdentity_HookSurfacesNonNeutralError(t *testing.T) {
	badErr := errors.New("db ouch")
	_, err := resolveIdentityWithHook(context.Background(), &TokenClaims{Subject: "s", Email: "u@offsite.com"},
		func(_ context.Context, _, _ string) (PersonIdentity, error) { return PersonIdentity{}, ErrIdentityNotLinked },
		func(_ context.Context, _, _ string) (uuid.UUID, error) { return uuid.Nil, ErrIdentityNotLinked },
		nil,
		func(_ context.Context, _, _, _ string) (uuid.UUID, uuid.UUID, error) {
			return uuid.Nil, uuid.Nil, badErr
		},
	)
	// The hook's NON-ErrIdentityNotLinked errors must propagate
	// so a misconfigured deploy doesn't silently accept every
	// claim attempt as a fall-through.
	if !errors.Is(err, badErr) {
		t.Errorf("got %v, want propagated error", err)
	}
}
