package meetings

import (
	"testing"

	"github.com/google/uuid"
)

// classifyMeetingType is pure (no DB), so we exercise it directly with
// constructed participants + internal-lookup maps. The cases mirror
// the v1.1 design doc §"Meeting type classification" rules.
func TestClassifyMeetingType(t *testing.T) {
	lead := internalRow{PersonID: uuid.New(), Role: "lead", DisplayName: "L"}
	contractor := internalRow{PersonID: uuid.New(), Role: "contractor", DisplayName: "C"}
	admin := internalRow{PersonID: uuid.New(), Role: "admin", DisplayName: "A"}

	tests := []struct {
		name         string
		participants []ClassifiedParticipant
		internals    map[string]internalRow
		want         MeetingType
	}{
		{
			name:         "empty -> unknown",
			participants: nil,
			internals:    map[string]internalRow{},
			want:         MeetingTypeUnknown,
		},
		{
			name: "lead + contractor -> one_on_one",
			participants: []ClassifiedParticipant{
				{Email: "lead@example.com", IsInternal: true, PersonID: lead.PersonID},
				{Email: "contractor@example.com", IsInternal: true, PersonID: contractor.PersonID},
			},
			internals: map[string]internalRow{
				"lead@example.com":       lead,
				"contractor@example.com": contractor,
			},
			want: MeetingTypeOneOnOne,
		},
		{
			name: "two leads -> internal (not one_on_one)",
			participants: []ClassifiedParticipant{
				{Email: "lead1@example.com", IsInternal: true, PersonID: lead.PersonID},
				{Email: "lead2@example.com", IsInternal: true, PersonID: lead.PersonID},
			},
			internals: map[string]internalRow{
				"lead1@example.com": lead,
				"lead2@example.com": lead,
			},
			want: MeetingTypeInternal,
		},
		{
			name: "three internals -> internal",
			participants: []ClassifiedParticipant{
				{Email: "lead@example.com", IsInternal: true},
				{Email: "contractor@example.com", IsInternal: true},
				{Email: "admin@example.com", IsInternal: true},
			},
			internals: map[string]internalRow{
				"lead@example.com":       lead,
				"contractor@example.com": contractor,
				"admin@example.com":      admin,
			},
			want: MeetingTypeInternal,
		},
		{
			name: "one external participant -> client_call",
			participants: []ClassifiedParticipant{
				{Email: "lead@example.com", IsInternal: true},
				{Email: "contractor@example.com", IsInternal: true},
				{Email: "outside@partner.com", IsInternal: false},
			},
			internals: map[string]internalRow{
				"lead@example.com":       lead,
				"contractor@example.com": contractor,
			},
			want: MeetingTypeClientCall,
		},
		{
			name: "only external -> client_call",
			participants: []ClassifiedParticipant{
				{Email: "outside1@partner.com", IsInternal: false},
				{Email: "outside2@partner.com", IsInternal: false},
			},
			internals: map[string]internalRow{},
			want:      MeetingTypeClientCall,
		},
		{
			name: "single internal participant -> unknown",
			participants: []ClassifiedParticipant{
				{Email: "lead@example.com", IsInternal: true},
			},
			internals: map[string]internalRow{"lead@example.com": lead},
			want:      MeetingTypeUnknown,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyMeetingType(tc.participants, tc.internals)
			if got != tc.want {
				t.Errorf("classifyMeetingType: got %q, want %q", got, tc.want)
			}
		})
	}
}

// parseStartedAt: documented Fireflies forms must round-trip cleanly;
// empty / garbage strings must error rather than producing zero time.
func TestParseStartedAt(t *testing.T) {
	good := []string{
		"2026-05-01T15:30:00Z",
		"2026-05-01T15:30:00.000Z",
		"2026-05-01T15:30:00+02:00",
		"2026-05-01T15:30:00.123-07:00",
	}
	for _, s := range good {
		t.Run("ok/"+s, func(t *testing.T) {
			got, err := parseStartedAt(s)
			if err != nil {
				t.Fatalf("parseStartedAt(%q): %v", s, err)
			}
			if got.IsZero() {
				t.Errorf("parseStartedAt(%q): got zero time", s)
			}
		})
	}
	bad := []string{"", "  ", "not-a-date", "2026-05-01"}
	for _, s := range bad {
		t.Run("err/"+s, func(t *testing.T) {
			if _, err := parseStartedAt(s); err == nil {
				t.Errorf("parseStartedAt(%q): expected error", s)
			}
		})
	}
}
