package meetings

import (
	"strings"
	"testing"
	"time"
)

// TestBuildLeadPrepUserPrompt_TruncatesOversizedTranscript pins the
// SCALE-003 bound: an over-budget transcript is deterministically
// truncated with an explicit marker, so the paid LLM call stays bounded
// in cost/latency regardless of transcript length.
func TestBuildLeadPrepUserPrompt_TruncatesOversizedTranscript(t *testing.T) {
	meeting := MeetingDetail{
		Title:           "Long meeting",
		StartedAt:       time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC),
		DurationMinutes: 60,
		OrganizerName:   "Lead",
	}
	line := FirefliesSentence{Text: strings.Repeat("word ", 40), SpeakerName: "Aurora", StartTimeSec: 1.0}
	// Enough sentences to comfortably exceed the byte budget.
	count := (maxLeadPrepTranscriptBytes / len(line.Text)) + 500
	big := make([]FirefliesSentence, count)
	for i := range big {
		big[i] = line
	}

	out := buildLeadPrepUserPrompt(meeting, big)

	if !strings.Contains(out, "transcript truncated for length") {
		t.Errorf("expected a truncation marker for an oversized transcript")
	}
	// Bounded: the transcript budget + template + marker + metadata. A few
	// KB of overhead is plenty; the point is it is NOT ~count*len(line).
	if len(out) > maxLeadPrepTranscriptBytes+5000 {
		t.Errorf("prompt length %d exceeds budget+overhead; the SCALE-003 cap is not enforced", len(out))
	}
}

// TestBuildLeadPrepUserPrompt_NoTruncationForNormalTranscript confirms a
// normal-length transcript is passed through whole, with no marker.
func TestBuildLeadPrepUserPrompt_NoTruncationForNormalTranscript(t *testing.T) {
	meeting := MeetingDetail{
		Title:           "Normal meeting",
		StartedAt:       time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC),
		DurationMinutes: 30,
		OrganizerName:   "Lead",
	}
	small := []FirefliesSentence{
		{Text: "Hello there", SpeakerName: "Lead", StartTimeSec: 0.5},
		{Text: "Hi, good to chat", SpeakerName: "Aurora", StartTimeSec: 2.0},
	}

	out := buildLeadPrepUserPrompt(meeting, small)

	if strings.Contains(out, "transcript truncated") {
		t.Errorf("did not expect a truncation marker for a normal transcript")
	}
	if !strings.Contains(out, "Hello there") || !strings.Contains(out, "Hi, good to chat") {
		t.Errorf("all sentences of a normal transcript should be present in the prompt")
	}
}

// TestBuildLeadPrepUserPrompt_FirstSentenceOverBudget: a single sentence
// that alone exceeds the byte budget is dropped entirely (no partial
// line) and the marker is present — the prompt carries zero transcript
// content but stays bounded. Guards the pathological one-giant-sentence
// input.
func TestBuildLeadPrepUserPrompt_FirstSentenceOverBudget(t *testing.T) {
	meeting := MeetingDetail{
		Title:           "Giant sentence",
		StartedAt:       time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC),
		DurationMinutes: 60,
		OrganizerName:   "Lead",
	}
	giant := FirefliesSentence{
		Text:         strings.Repeat("x", maxLeadPrepTranscriptBytes+1000),
		SpeakerName:  "Aurora",
		StartTimeSec: 1.0,
	}

	out := buildLeadPrepUserPrompt(meeting, []FirefliesSentence{giant})

	if !strings.Contains(out, "transcript truncated for length") {
		t.Errorf("expected the truncation marker when the first sentence alone exceeds the budget")
	}
	// The giant line must NOT appear even partially — truncation happens
	// at whole-line boundaries, so an over-budget first line is dropped
	// entirely rather than cut mid-line.
	if strings.Contains(out, giant.Text) {
		t.Errorf("over-budget first sentence should be dropped, not included")
	}
	if strings.Contains(out, strings.Repeat("x", 1000)) {
		t.Errorf("no partial fragment of the over-budget line should leak into the prompt")
	}
	if len(out) > maxLeadPrepTranscriptBytes {
		t.Errorf("prompt length %d exceeds the byte budget; a giant first sentence was not bounded", len(out))
	}
}

// TestBuildLeadPrepUserPrompt_WholeLineTruncation: truncation never cuts
// a sentence mid-line. Each emitted transcript line ends with a newline,
// so the last transcript line before the marker must be complete.
func TestBuildLeadPrepUserPrompt_WholeLineTruncation(t *testing.T) {
	meeting := MeetingDetail{
		Title:           "Whole line",
		StartedAt:       time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC),
		DurationMinutes: 60,
		OrganizerName:   "Lead",
	}
	line := FirefliesSentence{Text: strings.Repeat("z", 500), SpeakerName: "Aurora", StartTimeSec: 1.0}
	count := (maxLeadPrepTranscriptBytes / len(line.Text)) + 50
	big := make([]FirefliesSentence, count)
	for i := range big {
		big[i] = line
	}

	out := buildLeadPrepUserPrompt(meeting, big)

	if !strings.Contains(out, "transcript truncated for length") {
		t.Fatalf("expected a truncation marker")
	}
	// Everything before the marker is whole transcript lines; the segment
	// immediately preceding the marker must end in a complete line (newline),
	// i.e. no half-written "[...] Aurora: zzz" fragment.
	before, _, found := strings.Cut(out, "\n[transcript truncated for length")
	if !found {
		t.Fatalf("marker not found in output")
	}
	if !strings.HasSuffix(before, "\n") {
		t.Errorf("truncation cut a line mid-way; text before the marker does not end on a line boundary")
	}
}
