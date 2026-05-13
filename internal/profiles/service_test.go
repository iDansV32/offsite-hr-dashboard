package profiles_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"offsite.com/hr-dashboard/internal/profiles"
	"offsite.com/hr-dashboard/internal/testharness"
)

// service_test.go — M4.2 slice C.
//
// DB-backed tests for the profiles service. Covers:
//
//   * Self-read of an empty profile returns a populated
//     identity shape with HasRow=false.
//   * Self-update INSERTs the row; a second update UPDATEs
//     it; trigger writes history on both.
//   * Self-read includes Phone even when phone_visible_to_lead
//     is false (the lead-projection logic only applies on
//     non-self reads).
//   * Lead read of an assigned contractor returns the
//     projected shape; Phone is omitted when the flag is
//     false; included when the flag is true.
//   * Past-stewardship lead read works (A8 binding).
//   * Stranger lead → ErrUniformNotFound.
//   * Photo URL allowlist: empty + allowed-HTTPS accepted;
//     disallowed host rejected; http:// rejected.
//   * Audited wrapper writes the expected audit row pair.

// ---- helpers ----

func setup(t *testing.T) (h *testharness.Harness, ctx context.Context) {
	h2 := testharness.New(t)
	return h2, context.Background()
}

// seedPerson inserts a person row with a UUID-suffixed
// external_identity so subsequent test runs don't collide on
// the unique (identity_source, external_identity) index even
// when audit FKs prevent deleting the prior row.
func seedPerson(t *testing.T, h *testharness.Harness, role, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	uniq := name + "-" + uuid.New().String()[:8]
	err := h.Migration.QueryRow(context.Background(),
		`INSERT INTO people (role, display_name, identity_source, external_identity, auth_active)
		 VALUES ($1, $2, 'magic_link', $3, true) RETURNING id`,
		role, name, uniq,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed person %q: %v", name, err)
	}
	t.Cleanup(func() {
		// Best-effort: audit row pairs from the audited-read
		// test path FK-reference this person, so the DELETE
		// may fail. The append-only audit rows persist;
		// subsequent runs use a fresh UUID suffix so the
		// unique index won't collide.
		_ = cleanupPerson(h.Migration, id)
	})
	return id
}

func cleanupPerson(pool *pgxpool.Pool, id uuid.UUID) error {
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM person_profile_history WHERE person_id = $1`, id); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM person_profiles WHERE person_id = $1`, id); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx,
		`DELETE FROM relationships WHERE lead_id = $1 OR contractor_id = $1`, id); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DELETE FROM people WHERE id = $1`, id); err != nil {
		return err
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// ---- ReadMyProfile ----

func TestReadMyProfile_EmptyShape(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc empty")

	p, err := profiles.ReadMyProfile(ctx, h.App, person, uuid.New())
	if err != nil {
		t.Fatalf("ReadMyProfile: %v", err)
	}
	if p == nil {
		t.Fatal("nil profile")
	}
	if p.PersonID != person {
		t.Errorf("person id: got %v, want %v", p.PersonID, person)
	}
	if p.DisplayName != "M4.2 svc empty" {
		t.Errorf("display name: got %q", p.DisplayName)
	}
	if p.Role != "contractor" {
		t.Errorf("role: got %q", p.Role)
	}
	if p.HasRow {
		t.Errorf("HasRow: got true, want false (no profile row yet)")
	}
	if !p.Editable {
		t.Errorf("Editable: got false, want true (self-read)")
	}
	if p.ProfilePhotoURL != "" || p.AboutMe != "" || p.Phone != "" {
		t.Errorf("body fields should be empty on no-row read")
	}
	// Verify no row was actually created from the read.
	var count int
	if err := h.Migration.QueryRow(ctx, `SELECT count(*) FROM person_profiles WHERE person_id=$1`, person).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("read leaked a row: count=%d", count)
	}
}

// ---- UpdateMyProfile ----

func TestUpdateMyProfile_CreatesAndUpdates(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc create")

	// INSERT path: first update.
	out, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID:         person,
		RequestID:       uuid.New(),
		Hometown:        ptr("Austin"),
		CurrentLocation: ptr("Berlin, DE"),
		AboutMe:         ptr("I plan offsites."),
		Phone:           ptr("+1 555 1234"),
	})
	if err != nil {
		t.Fatalf("UpdateMyProfile (INSERT path): %v", err)
	}
	if !out.HasRow {
		t.Error("HasRow=false after INSERT; want true")
	}
	if out.Hometown != "Austin" || out.CurrentLocation != "Berlin, DE" {
		t.Errorf("INSERT round-trip: hometown=%q current_location=%q", out.Hometown, out.CurrentLocation)
	}
	if out.Phone != "+1 555 1234" {
		t.Errorf("Phone on self-read should be present; got %q", out.Phone)
	}

	// UPDATE path: only change one field.
	out2, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID:         person,
		RequestID:       uuid.New(),
		CurrentLocation: ptr("Lisbon, PT"),
	})
	if err != nil {
		t.Fatalf("UpdateMyProfile (UPDATE path): %v", err)
	}
	if out2.CurrentLocation != "Lisbon, PT" {
		t.Errorf("UPDATE current_location: got %q", out2.CurrentLocation)
	}
	// Other fields should be unchanged.
	if out2.Hometown != "Austin" {
		t.Errorf("UPDATE preserved hometown wrong: got %q", out2.Hometown)
	}
	if out2.AboutMe != "I plan offsites." {
		t.Errorf("UPDATE preserved about_me wrong: got %q", out2.AboutMe)
	}

	// Trigger should have written 2 history rows: 1 INSERT + 1 UPDATE.
	var count int
	if err := h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM person_profile_history WHERE person_id=$1`, person,
	).Scan(&count); err != nil {
		t.Fatalf("history count: %v", err)
	}
	if count != 2 {
		t.Errorf("history rows: got %d, want 2", count)
	}
}

func TestUpdateMyProfile_HireDateRoundtrip(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc hire")

	out, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID:   person,
		RequestID: uuid.New(),
		HireDate:  ptr("2024-03-14"),
	})
	if err != nil {
		t.Fatalf("UpdateMyProfile: %v", err)
	}
	if out.HireDate == nil {
		t.Fatal("HireDate nil after set")
	}
	if out.HireDate.Format("2006-01-02") != "2024-03-14" {
		t.Errorf("HireDate round-trip: got %v", out.HireDate)
	}

	// Empty string clears.
	out2, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID:   person,
		RequestID: uuid.New(),
		HireDate:  ptr(""),
	})
	if err != nil {
		t.Fatalf("UpdateMyProfile (clear): %v", err)
	}
	if out2.HireDate != nil {
		t.Errorf("HireDate after clear: got %v, want nil", out2.HireDate)
	}
}

func TestUpdateMyProfile_PhotoURLAllowlist(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc photo")

	// Empty allowed.
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(), ProfilePhotoURL: ptr(""),
	}); err != nil {
		t.Errorf("empty photo URL: got %v, want nil", err)
	}

	// Allowlisted host accepted.
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(),
		ProfilePhotoURL: ptr("https://lh3.googleusercontent.com/a/img"),
	}); err != nil {
		t.Errorf("allowed googleusercontent.com: got %v", err)
	}

	// gravatar.com (exact match).
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(),
		ProfilePhotoURL: ptr("https://gravatar.com/avatar/abc"),
	}); err != nil {
		t.Errorf("allowed gravatar.com: got %v", err)
	}

	// Disallowed host rejected.
	_, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(),
		ProfilePhotoURL: ptr("https://evil.com/avatar"),
	})
	if !errors.Is(err, profiles.ErrInvalidInput) {
		t.Errorf("disallowed host: got %v, want ErrInvalidInput", err)
	}

	// http:// rejected even on allowed host.
	_, err = profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(),
		ProfilePhotoURL: ptr("http://gravatar.com/avatar/abc"),
	})
	if !errors.Is(err, profiles.ErrInvalidInput) {
		t.Errorf("http:// scheme: got %v, want ErrInvalidInput", err)
	}

	// Suffix-anchor: evilgoogleusercontent.com must NOT match.
	_, err = profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(),
		ProfilePhotoURL: ptr("https://evilgoogleusercontent.com/x"),
	})
	if !errors.Is(err, profiles.ErrInvalidInput) {
		t.Errorf("suffix-not-prefix: got %v, want ErrInvalidInput", err)
	}
}

func TestUpdateMyProfile_AboutMeLimit(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc aboutlimit")

	// 4001 chars rejected at service layer.
	long := strings.Repeat("a", 4001)
	_, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(), AboutMe: &long,
	})
	if !errors.Is(err, profiles.ErrInvalidInput) {
		t.Errorf("oversize about_me: got %v, want ErrInvalidInput", err)
	}

	// 4000 exactly accepted.
	ok := strings.Repeat("a", 4000)
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(), AboutMe: &ok,
	}); err != nil {
		t.Errorf("about_me=4000: got %v, want nil", err)
	}
}

// ---- ReadPersonProfile ----

func TestReadPersonProfile_Self(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc selfread")

	// Seed a row first so HasRow is true.
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(),
		Phone: ptr("+1 555 1111"),
	}); err != nil {
		t.Fatalf("seed update: %v", err)
	}

	p, err := profiles.ReadPersonProfile(ctx, h.App, person, uuid.New(), person)
	if err != nil {
		t.Fatalf("ReadPersonProfile (self): %v", err)
	}
	if !p.Editable {
		t.Error("Editable=false on self-read; want true")
	}
	// Self-read MUST include phone even when phone_visible_to_lead=false.
	if p.Phone != "+1 555 1111" {
		t.Errorf("self-read phone: got %q, want included", p.Phone)
	}
}

func TestReadPersonProfile_LeadAssigned_PhoneHiddenByDefault(t *testing.T) {
	h, ctx := setup(t)
	lead := seedPerson(t, h, "lead", "M4.2 svc lead-1")
	contractor := seedPerson(t, h, "contractor", "M4.2 svc contractor-1")
	if _, err := h.Migration.Exec(ctx,
		`INSERT INTO relationships (lead_id, contractor_id) VALUES ($1, $2)`, lead, contractor); err != nil {
		t.Fatalf("seed relationship: %v", err)
	}
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: contractor, RequestID: uuid.New(),
		Phone: ptr("+1 555 2222"),
		// phone_visible_to_lead defaults to false.
	}); err != nil {
		t.Fatalf("seed update: %v", err)
	}

	p, err := profiles.ReadPersonProfile(ctx, h.App, lead, uuid.New(), contractor)
	if err != nil {
		t.Fatalf("ReadPersonProfile (lead): %v", err)
	}
	if p.Editable {
		t.Error("Editable=true on lead-read; want false")
	}
	if p.Phone != "" {
		t.Errorf("A4: phone leaked to lead with flag=false: got %q", p.Phone)
	}
	if p.PhoneVisibleToLead {
		t.Error("lead projection should always show PhoneVisibleToLead=false (it's private metadata)")
	}
}

func TestReadPersonProfile_LeadAssigned_PhoneVisibleWhenFlagTrue(t *testing.T) {
	h, ctx := setup(t)
	lead := seedPerson(t, h, "lead", "M4.2 svc lead-2")
	contractor := seedPerson(t, h, "contractor", "M4.2 svc contractor-2")
	if _, err := h.Migration.Exec(ctx,
		`INSERT INTO relationships (lead_id, contractor_id) VALUES ($1, $2)`, lead, contractor); err != nil {
		t.Fatalf("seed relationship: %v", err)
	}
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: contractor, RequestID: uuid.New(),
		Phone:              ptr("+1 555 3333"),
		PhoneVisibleToLead: ptr(true),
	}); err != nil {
		t.Fatalf("seed update: %v", err)
	}

	p, err := profiles.ReadPersonProfile(ctx, h.App, lead, uuid.New(), contractor)
	if err != nil {
		t.Fatalf("ReadPersonProfile (lead): %v", err)
	}
	if p.Phone != "+1 555 3333" {
		t.Errorf("phone visible with flag=true: got %q", p.Phone)
	}
}

func TestReadPersonProfile_LeadPastStewardship(t *testing.T) {
	h, ctx := setup(t)
	lead := seedPerson(t, h, "lead", "M4.2 svc lead-past")
	contractor := seedPerson(t, h, "contractor", "M4.2 svc contractor-past")
	if _, err := h.Migration.Exec(ctx,
		`INSERT INTO relationships (lead_id, contractor_id, started_at, ended_at)
		 VALUES ($1, $2, NOW() - INTERVAL '12 months', NOW() - INTERVAL '1 month')`,
		lead, contractor); err != nil {
		t.Fatalf("seed past relationship: %v", err)
	}
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: contractor, RequestID: uuid.New(), Hometown: ptr("Lisboa"),
	}); err != nil {
		t.Fatalf("seed update: %v", err)
	}

	p, err := profiles.ReadPersonProfile(ctx, h.App, lead, uuid.New(), contractor)
	if err != nil {
		t.Fatalf("A8: past-stewardship lead read: %v", err)
	}
	if p.Hometown != "Lisboa" {
		t.Errorf("past-stewardship lead saw: got hometown=%q, want Lisboa", p.Hometown)
	}
}

func TestReadPersonProfile_StrangerLeadDenied(t *testing.T) {
	h, ctx := setup(t)
	strangerLead := seedPerson(t, h, "lead", "M4.2 svc stranger")
	contractor := seedPerson(t, h, "contractor", "M4.2 svc target")
	// NO relationship between strangerLead and contractor.
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: contractor, RequestID: uuid.New(), Hometown: ptr("Madrid"),
	}); err != nil {
		t.Fatalf("seed update: %v", err)
	}

	_, err := profiles.ReadPersonProfile(ctx, h.App, strangerLead, uuid.New(), contractor)
	if !errors.Is(err, profiles.ErrUniformNotFound) {
		t.Errorf("stranger lead read: got %v, want ErrUniformNotFound", err)
	}
}

// ---- Audited wrapper ----

func TestReadPersonProfileAudited_LeadEmitsRowPair(t *testing.T) {
	h, ctx := setup(t)
	lead := seedPerson(t, h, "lead", "M4.2 svc audit-lead")
	contractor := seedPerson(t, h, "contractor", "M4.2 svc audit-c")
	if _, err := h.Migration.Exec(ctx,
		`INSERT INTO relationships (lead_id, contractor_id) VALUES ($1, $2)`, lead, contractor); err != nil {
		t.Fatalf("seed relationship: %v", err)
	}
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: contractor, RequestID: uuid.New(), Hometown: ptr("Auditcity"),
	}); err != nil {
		t.Fatalf("seed update: %v", err)
	}

	// Lead read: expect 1 auth + 1 delivery.
	reqAllow := uuid.New()
	if _, err := profiles.ReadPersonProfileAudited(ctx, h.App, lead, reqAllow, contractor); err != nil {
		t.Fatalf("audited lead read: %v", err)
	}
	var nAuth, nDeliv int
	h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_authorization_decisions
		   WHERE request_id=$1 AND record_type='person_profile' AND record_id=$2`,
		reqAllow, contractor,
	).Scan(&nAuth)
	h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_delivery_results WHERE request_id=$1`, reqAllow,
	).Scan(&nDeliv)
	if nAuth != 1 || nDeliv != 1 {
		t.Errorf("audit on allow: nAuth=%d nDeliv=%d, want 1 each", nAuth, nDeliv)
	}

	// Stranger lead read: expect 1 auth (deny_no_grant) + 0 delivery.
	stranger := seedPerson(t, h, "lead", "M4.2 svc audit-stranger")
	reqDeny := uuid.New()
	_, err := profiles.ReadPersonProfileAudited(ctx, h.App, stranger, reqDeny, contractor)
	if !errors.Is(err, profiles.ErrUniformNotFound) {
		t.Errorf("stranger audited read: got %v, want ErrUniformNotFound", err)
	}
	var nAuthDeny, nDelivDeny int
	h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_authorization_decisions WHERE request_id=$1`, reqDeny,
	).Scan(&nAuthDeny)
	h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_delivery_results WHERE request_id=$1`, reqDeny,
	).Scan(&nDelivDeny)
	if nAuthDeny != 1 {
		t.Errorf("deny: nAuth=%d, want 1 (deny_no_grant)", nAuthDeny)
	}
	if nDelivDeny != 0 {
		t.Errorf("deny: nDeliv=%d, want 0 (no fetch happened)", nDelivDeny)
	}
}

func TestReadPersonProfileAudited_SelfNoAuditRow(t *testing.T) {
	h, ctx := setup(t)
	person := seedPerson(t, h, "contractor", "M4.2 svc audit-self")
	if _, err := profiles.UpdateMyProfile(ctx, h.App, profiles.UpdateProfileInput{
		ActorID: person, RequestID: uuid.New(), Hometown: ptr("Myhome"),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	reqID := uuid.New()
	if _, err := profiles.ReadPersonProfileAudited(ctx, h.App, person, reqID, person); err != nil {
		t.Fatalf("audited self-read: %v", err)
	}
	var nAuth, nDeliv int
	h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_authorization_decisions WHERE request_id=$1`, reqID,
	).Scan(&nAuth)
	h.Migration.QueryRow(ctx,
		`SELECT count(*) FROM audit.read_delivery_results WHERE request_id=$1`, reqID,
	).Scan(&nDeliv)
	if nAuth != 0 || nDeliv != 0 {
		t.Errorf("A5 binding: self-read should not audit; got nAuth=%d nDeliv=%d", nAuth, nDeliv)
	}
}

// ---- Input validation ----

func TestReadMyProfile_ZeroIDsRejected(t *testing.T) {
	h := testharness.New(t)
	ctx := context.Background()
	_, err := profiles.ReadMyProfile(ctx, h.App, uuid.Nil, uuid.New())
	if !errors.Is(err, profiles.ErrInvalidInput) {
		t.Errorf("nil ActorID: got %v, want ErrInvalidInput", err)
	}
	_, err = profiles.ReadMyProfile(ctx, h.App, uuid.New(), uuid.Nil)
	if !errors.Is(err, profiles.ErrInvalidInput) {
		t.Errorf("nil RequestID: got %v, want ErrInvalidInput", err)
	}
}
