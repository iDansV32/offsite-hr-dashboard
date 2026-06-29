package meetings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// maxFirefliesResponseBytes caps how much of a single Fireflies HTTP
// response is read into memory. A long meeting's transcript is the
// largest payload; 32 MiB is far above any real transcript while still
// bounding a runaway or garbage response. Without a cap, io.ReadAll on a
// hostile/oversized body can exhaust the (single-replica) process —
// REL-002.
const maxFirefliesResponseBytes = 32 << 20 // 32 MiB

// readLimited reads up to maxBytes from r and returns an error if the
// source would exceed it, so an oversized response fails fast instead of
// being read unboundedly into memory. The +1 read lets us distinguish
// "exactly at the cap" (allowed) from "over the cap" (rejected).
func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response exceeded %d-byte limit", maxBytes)
	}
	return body, nil
}

// FirefliesClient is the slice of the Fireflies API the sync needs.
// Kept narrow on purpose: the LiveClient implements the metadata
// subset of the documented GraphQL API; the FakeClient supplies
// deterministic fixtures for tests; future M3.1b will widen the
// interface to include summary/action-item fetches.
type FirefliesClient interface {
	// GetTranscriptSentences fetches the sentence list for ONE
	// meeting on demand (M3.4.1 Stage 3). The transcript content
	// is returned in process memory only — callers must NOT
	// persist it. The second return value is the response body
	// size in bytes, surfaced so the service layer can record it
	// in audit.transcript_fetches without recording the content.
	//
	// Returns an empty slice (not nil) + 0 bytes when Fireflies
	// returns a transcript with no sentences (rare; live or
	// in-progress meetings might). Returns an error on transport
	// failure, non-2xx, GraphQL errors, or auth failure.
	GetTranscriptSentences(ctx context.Context, firefliesMeetingID string) ([]FirefliesSentence, int, error)

	// GetSummary fetches Fireflies' native summary fields for
	// ONE meeting on demand (M3.4.1 Stage 2). Same memory-only
	// contract as GetTranscriptSentences: the FirefliesSummary
	// is returned for one render's lifetime and MUST NOT be
	// persisted. Returns the response body size in bytes so the
	// service layer can record bytes_fetched in
	// audit.transcript_fetches (under fetch_kind='summary')
	// without recording the content.
	//
	// Projects only Fireflies-native non-scoring fields
	// (overview, short_summary, action_items, topics_discussed,
	// outline). Sentiment, engagement, talk-time, and any
	// scoring surface is NOT projected — banned by M3.4.1
	// §5d.ii product-copy rules.
	GetSummary(ctx context.Context, firefliesMeetingID string) (FirefliesSummary, int, error)

	// ListTranscripts paginates the documented transcripts(...) query.
	// Returns up to `limit` transcripts starting at offset `skip`. The
	// caller is responsible for paging until a short page comes back.
	//
	// fromDate / toDate may be zero values to disable that side of the
	// window (the Fireflies API accepts a missing arg, not a sentinel).
	ListTranscripts(ctx context.Context, params ListTranscriptsParams) ([]FirefliesTranscript, error)
}

// ListTranscriptsParams is the input shape for paginated transcript
// fetches. Fields map directly onto the Fireflies GraphQL arguments
// (limit, skip, fromDate, toDate) per the v1.1 design doc.
type ListTranscriptsParams struct {
	Limit    int
	Skip     int
	FromDate time.Time
	ToDate   time.Time
}

// LiveClient calls api.fireflies.ai over HTTPS GraphQL with a static
// bearer token. Constructed by NewLiveClient; APIKey is required and
// never logged.
type LiveClient struct {
	Endpoint   string        // defaults to https://api.fireflies.ai/graphql
	APIKey     string        // server-side env var; never logged or returned
	HTTPClient *http.Client  // defaults to a 30s-timeout client
}

// NewLiveClient returns a LiveClient with safe defaults. The APIKey
// argument is required; an empty key returns an error rather than a
// client that will 401 on every call.
func NewLiveClient(apiKey string) (*LiveClient, error) {
	if apiKey == "" {
		return nil, errors.New("meetings: NewLiveClient requires apiKey")
	}
	return &LiveClient{
		Endpoint:   "https://api.fireflies.ai/graphql",
		APIKey:     apiKey,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// graphqlPayload is the wire shape POSTed to the Fireflies endpoint.
type graphqlPayload struct {
	Query     string                 `json:"query"`
	Variables map[string]interface{} `json:"variables,omitempty"`
}

// listTranscriptsResponse mirrors the data returned by the
// transcripts(...) query. Only the M3.1a fields are projected — adding
// a field here is the single point where a future regression could
// pull AI-derived content; M3.1b will widen this struct in lockstep
// with the posture gate.
type listTranscriptsResponse struct {
	Data struct {
		Transcripts []rawTranscript `json:"transcripts"`
	} `json:"data"`
	Errors []graphqlError `json:"errors"`
}

type rawTranscript struct {
	ID               string         `json:"id"`
	Title            string         `json:"title"`
	DateString       string         `json:"dateString"`
	Duration         float64        `json:"duration"`
	OrganizerEmail   string         `json:"organizer_email"`
	TranscriptURL    string         `json:"transcript_url"`
	MeetingLink      string         `json:"meeting_link"`
	IsLive           bool           `json:"is_live"`
	MeetingAttendees []rawAttendee  `json:"meeting_attendees"`
}

type rawAttendee struct {
	Email       string `json:"email"`
	DisplayName string `json:"displayName"`
}

type graphqlError struct {
	Message string `json:"message"`
}

const transcriptsQuery = `
query Transcripts($limit: Int, $skip: Int, $fromDate: DateTime, $toDate: DateTime) {
  transcripts(limit: $limit, skip: $skip, fromDate: $fromDate, toDate: $toDate) {
    id
    title
    dateString
    duration
    organizer_email
    transcript_url
    meeting_link
    is_live
    meeting_attendees {
      email
      displayName
    }
  }
}
`

// M3.4.1 Stage 3 — single-transcript query for the sentences
// projection. Fetches one transcript by id, projecting ONLY the
// fields needed to render the transcript panel:
//   - sentences.index (ordering)
//   - sentences.text (content)
//   - sentences.speaker_name (verbatim label; not mapped to people.id)
//   - sentences.start_time (seconds offset for the timestamp display)
// Deliberately does NOT project summary, action_items, topics_discussed,
// outline, or any sentiment field. Stage 2 (summary panel) uses a
// separate query under the same posture; combining them here would
// silently mix the two surfaces.
const transcriptSentencesQuery = `
query TranscriptSentences($id: String!) {
  transcript(id: $id) {
    id
    sentences {
      index
      text
      speaker_name
      start_time
    }
  }
}
`

// M3.4.1 Stage 2 — single-transcript query for the summary
// projection. Five Fireflies-native fields, NO sentiment / no
// scoring / no engagement metrics. The exclusion is binding:
// even if Fireflies' API exposes those fields, this query MUST
// NOT pull them. A future contributor tempted to add them
// should re-read M3.4.1 §5d.ii (banned vocabulary) + the
// design's "no scoring surface" position.
const transcriptSummaryQuery = `
query TranscriptSummary($id: String!) {
  transcript(id: $id) {
    id
    summary {
      overview
      short_summary
      action_items
      topics_discussed
      outline
    }
  }
}
`

// ListTranscripts issues the documented transcripts query and projects
// the response into our domain type. Network errors, non-2xx
// responses, and GraphQL-level error arrays all surface as errors.
func (c *LiveClient) ListTranscripts(ctx context.Context, params ListTranscriptsParams) ([]FirefliesTranscript, error) {
	vars := map[string]interface{}{}
	if params.Limit > 0 {
		vars["limit"] = params.Limit
	}
	if params.Skip > 0 {
		vars["skip"] = params.Skip
	}
	if !params.FromDate.IsZero() {
		vars["fromDate"] = params.FromDate.UTC().Format(time.RFC3339)
	}
	if !params.ToDate.IsZero() {
		vars["toDate"] = params.ToDate.UTC().Format(time.RFC3339)
	}

	payload, err := json.Marshal(graphqlPayload{Query: transcriptsQuery, Variables: vars})
	if err != nil {
		return nil, fmt.Errorf("meetings: marshal graphql: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("meetings: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("meetings: post fireflies: %w", err)
	}
	defer resp.Body.Close()

	body, err := readLimited(resp.Body, maxFirefliesResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("meetings: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("meetings: fireflies http %d: %s", resp.StatusCode, truncate(string(body), 256))
	}

	var parsed listTranscriptsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("meetings: decode response: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return nil, fmt.Errorf("meetings: fireflies graphql error: %s", parsed.Errors[0].Message)
	}

	out := make([]FirefliesTranscript, 0, len(parsed.Data.Transcripts))
	for _, t := range parsed.Data.Transcripts {
		attendees := make([]FirefliesAttendee, 0, len(t.MeetingAttendees))
		for _, a := range t.MeetingAttendees {
			attendees = append(attendees, FirefliesAttendee{
				Email:       a.Email,
				DisplayName: a.DisplayName,
			})
		}
		out = append(out, FirefliesTranscript{
			ID:             t.ID,
			Title:          t.Title,
			DateString:     t.DateString,
			Duration:       t.Duration,
			OrganizerEmail: t.OrganizerEmail,
			TranscriptURL:  t.TranscriptURL,
			MeetingLink:    t.MeetingLink,
			IsLive:         t.IsLive,
			Attendees:      attendees,
		})
	}
	return out, nil
}

// GetTranscriptSentences implements the Stage 3 transcript-fetch
// contract over HTTPS GraphQL. Mirrors ListTranscripts's transport
// shape (POST, Bearer, JSON), but uses the single-transcript query.
//
// The second return value is len(response body bytes) so the
// service layer can populate audit.transcript_fetches.bytes_fetched
// without inspecting (let alone persisting) the sentence text.
func (c *LiveClient) GetTranscriptSentences(ctx context.Context, firefliesMeetingID string) ([]FirefliesSentence, int, error) {
	if firefliesMeetingID == "" {
		return nil, 0, errors.New("meetings: GetTranscriptSentences requires firefliesMeetingID")
	}
	vars := map[string]interface{}{"id": firefliesMeetingID}
	payload, err := json.Marshal(graphqlPayload{Query: transcriptSentencesQuery, Variables: vars})
	if err != nil {
		return nil, 0, fmt.Errorf("meetings: marshal graphql: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, fmt.Errorf("meetings: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("meetings: post fireflies: %w", err)
	}
	defer resp.Body.Close()

	body, err := readLimited(resp.Body, maxFirefliesResponseBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("meetings: read response: %w", err)
	}
	bytesFetched := len(body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, bytesFetched, fmt.Errorf("meetings: fireflies http %d: %s",
			resp.StatusCode, truncate(string(body), 256))
	}

	var parsed transcriptSentencesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, bytesFetched, fmt.Errorf("meetings: decode response: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return nil, bytesFetched, fmt.Errorf("meetings: fireflies graphql error: %s", parsed.Errors[0].Message)
	}

	// Project into the domain type. Allocate to len so callers
	// get a non-nil slice (empty == empty, not unset) when
	// Fireflies returns a transcript with zero sentences.
	src := parsed.Data.Transcript.Sentences
	out := make([]FirefliesSentence, 0, len(src))
	for _, s := range src {
		out = append(out, FirefliesSentence{
			Index:        s.Index,
			Text:         s.Text,
			SpeakerName:  s.SpeakerName,
			StartTimeSec: s.StartTime,
		})
	}
	return out, bytesFetched, nil
}

// transcriptSentencesResponse is the wire shape of the single-
// transcript GraphQL query. Mirrors listTranscriptsResponse's
// nested data/errors shape; only the projection differs.
type transcriptSentencesResponse struct {
	Data struct {
		Transcript struct {
			ID        string                  `json:"id"`
			Sentences []transcriptSentenceRaw `json:"sentences"`
		} `json:"transcript"`
	} `json:"data"`
	Errors []graphqlError `json:"errors"`
}

type transcriptSentenceRaw struct {
	Index       int     `json:"index"`
	Text        string  `json:"text"`
	SpeakerName string  `json:"speaker_name"`
	StartTime   float64 `json:"start_time"`
}

// GetSummary implements the Stage 2 summary-fetch contract over
// HTTPS GraphQL. Same transport + auth shape as the other
// LiveClient methods. Returns the FirefliesSummary projection
// (overview, short_summary, action_items, topics_discussed,
// outline) and len(response body bytes) so the service layer
// can audit the fetch without inspecting content.
//
// Stage 2 audit goes to audit.transcript_fetches with
// fetch_kind='summary' (migration 023). The transport layer
// here is content-agnostic; the no-persistence invariant lives
// in the service caller.
func (c *LiveClient) GetSummary(ctx context.Context, firefliesMeetingID string) (FirefliesSummary, int, error) {
	if firefliesMeetingID == "" {
		return FirefliesSummary{}, 0, errors.New("meetings: GetSummary requires firefliesMeetingID")
	}
	vars := map[string]interface{}{"id": firefliesMeetingID}
	payload, err := json.Marshal(graphqlPayload{Query: transcriptSummaryQuery, Variables: vars})
	if err != nil {
		return FirefliesSummary{}, 0, fmt.Errorf("meetings: marshal graphql: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return FirefliesSummary{}, 0, fmt.Errorf("meetings: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return FirefliesSummary{}, 0, fmt.Errorf("meetings: post fireflies: %w", err)
	}
	defer resp.Body.Close()

	body, err := readLimited(resp.Body, maxFirefliesResponseBytes)
	if err != nil {
		return FirefliesSummary{}, 0, fmt.Errorf("meetings: read response: %w", err)
	}
	bytesFetched := len(body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return FirefliesSummary{}, bytesFetched, fmt.Errorf("meetings: fireflies http %d: %s",
			resp.StatusCode, truncate(string(body), 256))
	}

	var parsed transcriptSummaryResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return FirefliesSummary{}, bytesFetched, fmt.Errorf("meetings: decode response: %w", err)
	}
	if len(parsed.Errors) > 0 {
		return FirefliesSummary{}, bytesFetched, fmt.Errorf("meetings: fireflies graphql error: %s", parsed.Errors[0].Message)
	}

	s := parsed.Data.Transcript.Summary
	out := FirefliesSummary{
		Overview:        s.Overview,
		ShortSummary:    s.ShortSummary,
		ActionItems:     s.ActionItems,
		Outline:         s.Outline,
		TopicsDiscussed: make([]string, 0, len(s.TopicsDiscussed)),
	}
	out.TopicsDiscussed = append(out.TopicsDiscussed, s.TopicsDiscussed...)
	return out, bytesFetched, nil
}

// transcriptSummaryResponse is the wire shape of the summary
// GraphQL query. Nested under data.transcript.summary{} per
// Fireflies' schema. Field names match the documented schema's
// snake_case; we project into FirefliesSummary's camel-cased Go
// field names.
type transcriptSummaryResponse struct {
	Data struct {
		Transcript struct {
			ID      string             `json:"id"`
			Summary transcriptSummary  `json:"summary"`
		} `json:"transcript"`
	} `json:"data"`
	Errors []graphqlError `json:"errors"`
}

type transcriptSummary struct {
	Overview        string   `json:"overview"`
	ShortSummary    string   `json:"short_summary"`
	ActionItems     string   `json:"action_items"`
	TopicsDiscussed []string `json:"topics_discussed"`
	Outline         string   `json:"outline"`
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// FakeClient returns canned transcripts. Used by service-level tests
// to exercise the sync, classification, and mapping logic without an
// HTTP layer. Tests configure Pages to control pagination behaviour
// (one page per call, then an empty page to terminate the loop).
type FakeClient struct {
	Pages [][]FirefliesTranscript
	// Calls records the params of each ListTranscripts call so tests
	// can assert paging shape (limit, skip progression).
	Calls []ListTranscriptsParams
	// Err, if non-nil, is returned on the next call. Set per-test to
	// exercise error paths.
	Err error

	// M3.4.1 Stage 3 — canned sentence responses keyed by
	// fireflies_meeting_id. Tests populate Sentences[ffID] with the
	// payload they want GetTranscriptSentences to return. A missing
	// key returns ErrTranscriptNotFound to mirror the LiveClient's
	// 404 behaviour for unknown ids.
	Sentences map[string][]FirefliesSentence
	// SentencesErr, if non-nil for a given ffID, is returned on that
	// id's GetTranscriptSentences call. Per-id error injection for
	// failed/timeout paths.
	SentencesErr map[string]error
	// SentenceCalls records each GetTranscriptSentences invocation so
	// tests can assert call sites + counts.
	SentenceCalls []string

	// M3.4.1 Stage 2 — canned summary responses keyed by
	// fireflies_meeting_id. Same shape as Sentences. Missing key
	// returns ErrSummaryNotFound.
	Summaries map[string]FirefliesSummary
	// SummariesErr, if non-nil for a given ffID, is returned on
	// that id's GetSummary call. Per-id error injection.
	SummariesErr map[string]error
	// SummaryCalls records each GetSummary invocation.
	SummaryCalls []string
}

// ErrTranscriptNotFound is returned by the FakeClient when
// GetTranscriptSentences is called with a fireflies_meeting_id
// that has no canned payload. Surfaces as a non-nil error so the
// service layer's audit-row outcome lands as 'failed' just like
// it would on a real Fireflies 404.
var ErrTranscriptNotFound = errors.New("meetings: transcript not found (fake client)")

// GetTranscriptSentences is the FakeClient's Stage 3 hook. Records
// the call, returns the canned response or the canned error. Body
// size returned as len(text)*sentences for a deterministic
// audit-bytes value tests can assert.
func (f *FakeClient) GetTranscriptSentences(_ context.Context, firefliesMeetingID string) ([]FirefliesSentence, int, error) {
	f.SentenceCalls = append(f.SentenceCalls, firefliesMeetingID)
	if f.SentencesErr != nil {
		if err, ok := f.SentencesErr[firefliesMeetingID]; ok && err != nil {
			return nil, 0, err
		}
	}
	if f.Sentences == nil {
		return nil, 0, ErrTranscriptNotFound
	}
	out, ok := f.Sentences[firefliesMeetingID]
	if !ok {
		return nil, 0, ErrTranscriptNotFound
	}
	// Deterministic bytes: rough estimate of payload size for
	// audit assertions. Sum sentence text lengths + speaker label
	// lengths; constant overhead is unnecessary detail.
	bytes := 0
	for _, s := range out {
		bytes += len(s.Text) + len(s.SpeakerName)
	}
	return out, bytes, nil
}

// ErrSummaryNotFound mirrors ErrTranscriptNotFound — returned by
// the FakeClient when GetSummary is called with no canned payload.
// Real Fireflies would return a transcript with empty summary
// fields in many cases (e.g. live or short meetings); for tests
// that want that shape, populate Summaries[ffID] with a
// zero-value FirefliesSummary.
var ErrSummaryNotFound = errors.New("meetings: summary not found (fake client)")

// GetSummary is the FakeClient's Stage 2 hook. Same shape as
// GetTranscriptSentences: records the call, returns canned
// response or error. Deterministic bytes from the projection's
// string-length sum so tests can assert audit.bytes_fetched.
func (f *FakeClient) GetSummary(_ context.Context, firefliesMeetingID string) (FirefliesSummary, int, error) {
	f.SummaryCalls = append(f.SummaryCalls, firefliesMeetingID)
	if f.SummariesErr != nil {
		if err, ok := f.SummariesErr[firefliesMeetingID]; ok && err != nil {
			return FirefliesSummary{}, 0, err
		}
	}
	if f.Summaries == nil {
		return FirefliesSummary{}, 0, ErrSummaryNotFound
	}
	out, ok := f.Summaries[firefliesMeetingID]
	if !ok {
		return FirefliesSummary{}, 0, ErrSummaryNotFound
	}
	// Deterministic byte estimate: sum every string field's
	// length. Topics array sums each element's length.
	bytes := len(out.Overview) + len(out.ShortSummary) +
		len(out.ActionItems) + len(out.Outline)
	for _, t := range out.TopicsDiscussed {
		bytes += len(t)
	}
	return out, bytes, nil
}

// ListTranscripts pops the next page from Pages. Returns empty when
// exhausted (matching the live API's "end of pagination" shape).
func (f *FakeClient) ListTranscripts(_ context.Context, params ListTranscriptsParams) ([]FirefliesTranscript, error) {
	f.Calls = append(f.Calls, params)
	if f.Err != nil {
		return nil, f.Err
	}
	if len(f.Pages) == 0 {
		return nil, nil
	}
	page := f.Pages[0]
	f.Pages = f.Pages[1:]
	return page, nil
}
