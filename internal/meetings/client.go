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

// FirefliesClient is the slice of the Fireflies API the sync needs.
// Kept narrow on purpose: the LiveClient implements the metadata
// subset of the documented GraphQL API; the FakeClient supplies
// deterministic fixtures for tests; future M3.1b will widen the
// interface to include summary/action-item fetches.
type FirefliesClient interface {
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

	body, err := io.ReadAll(resp.Body)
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
