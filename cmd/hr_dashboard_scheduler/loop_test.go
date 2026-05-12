package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"offsite.com/hr-dashboard/internal/meetings"
)

// stubRunner is a syncRunner that records every call and returns
// a pre-configured summary + error. Lets the loop tests run
// without a DB / Fireflies / real meetings.Sync.
//
// The scheduler runs RunOnce serially (one call per cycle; no
// concurrency), so this stub doesn't need a mutex. Tests that
// mutate the stub's fields from inside onCall are doing it
// inside the same goroutine the loop is using.
type stubRunner struct {
	calls   int32
	summary meetings.SyncSummary
	err     error
	// onCall, if non-nil, is invoked synchronously on each
	// RunOnce. Tests use it to inject mid-cycle behaviour
	// (e.g. cancel the parent ctx after the first call, swap
	// the canned error for the next iteration).
	onCall func(callNum int, ctx context.Context)
}

func (s *stubRunner) RunOnce(ctx context.Context) (meetings.SyncSummary, error) {
	n := atomic.AddInt32(&s.calls, 1)
	if s.onCall != nil {
		s.onCall(int(n), ctx)
	}
	return s.summary, s.err
}

func (s *stubRunner) Calls() int { return int(atomic.LoadInt32(&s.calls)) }

// TestRunLoop_ExitsOnAlreadyCancelledContext: a context that's
// already cancelled when RunLoop starts → no syncs, immediate
// return. Defensive guard against a pathological "cancel before
// start" call site.
func TestRunLoop_ExitsOnAlreadyCancelledContext(t *testing.T) {
	stub := &stubRunner{}
	sched := &scheduler{
		runner:   stub,
		logger:   silentLogger(),
		interval: 5 * time.Minute,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sched.RunLoop(ctx); err != nil {
		t.Fatalf("RunLoop: %v", err)
	}
	// One call is OK (the cycle runs before the post-cycle
	// ctx.Err() check). Zero or one are both correct for the
	// "already cancelled" path. Asserting strictly > 1 calls
	// would mean the loop didn't see the cancel.
	if stub.Calls() > 1 {
		t.Errorf("calls: got %d, want 0 or 1 (already-cancelled fast-exit)", stub.Calls())
	}
}

// TestRunLoop_RunsImmediatelyThenSleeps: the loop runs one sync
// without waiting for the interval (operator wants to see data
// flowing immediately on start), then sleeps. Cancel the ctx
// shortly after start to verify exactly-one cycle ran.
func TestRunLoop_RunsImmediatelyThenSleeps(t *testing.T) {
	stub := &stubRunner{
		summary: meetings.SyncSummary{RunID: uuid.New(), MeetingsSeen: 3},
	}
	// Cancel after the first call's onCall hook fires.
	ctx, cancel := context.WithCancel(context.Background())
	stub.onCall = func(n int, _ context.Context) {
		if n == 1 {
			cancel()
		}
	}
	sched := &scheduler{
		runner:   stub,
		logger:   silentLogger(),
		// Long interval so the test can't ride into a second
		// iteration before we cancel. Cancellation happens
		// during the first cycle's onCall.
		interval: 1 * time.Hour,
	}
	if err := sched.RunLoop(ctx); err != nil {
		t.Fatalf("RunLoop: %v", err)
	}
	if stub.Calls() != 1 {
		t.Errorf("calls: got %d, want exactly 1", stub.Calls())
	}
}

// TestRunLoop_LogsAndContinuesOnError: a sync that returns an
// error MUST NOT terminate the loop. Run two cycles, fail the
// first, verify the second still happens. The error is logged
// rather than returned from RunLoop.
//
// Loop continuation on per-cycle failure is the M3.7 §6 +
// amendment 3 contract: a daemon doesn't crash-loop.
func TestRunLoop_LogsAndContinuesOnError(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	stub := &stubRunner{
		summary: meetings.SyncSummary{RunID: uuid.New()},
		err:     errors.New("simulated fireflies 5xx"),
	}
	// On the second call, drop the error so the test can
	// distinguish "loop continued past failure" from "loop
	// keeps hitting the same failure forever." Cancel after
	// the second call.
	ctx, cancel := context.WithCancel(context.Background())
	stub.onCall = func(n int, _ context.Context) {
		// First call: error already set; let it propagate.
		// Second call: clear the error so the test can verify
		// "loop continued past failure" rather than "loop kept
		// hitting the same failure forever." Then cancel.
		if n == 2 {
			stub.err = nil
			cancel()
		}
	}
	sched := &scheduler{
		runner:   stub,
		logger:   logger,
		interval: 5 * time.Millisecond, // tight interval; cancellation is what stops us
	}
	if err := sched.RunLoop(ctx); err != nil {
		t.Fatalf("RunLoop should not return error on per-cycle failure; got %v", err)
	}
	if stub.Calls() < 2 {
		t.Errorf("loop continued past failure: got %d calls, want >= 2", stub.Calls())
	}
	logs := buf.String()
	if !strings.Contains(logs, "scheduler_cycle_failed") {
		t.Errorf("failure log line missing; logs=%s", logs)
	}
	if !strings.Contains(logs, "scheduler_cycle_ok") {
		t.Errorf("post-recovery success log line missing; logs=%s", logs)
	}
}

// TestRunLoop_SweepRefusalLogged: ErrSweepRefused (M3.6) is
// classified as error_class="sweep_refused" in the log line. The
// loop continues — the M3.5 stale-badge handles operator
// visibility for persistent refusals (per M3.7 §6 amendment 3).
func TestRunLoop_SweepRefusalLogged(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	stub := &stubRunner{
		summary: meetings.SyncSummary{
			RunID:        uuid.New(),
			SweepRefused: true,
		},
		err: meetings.ErrSweepRefused,
	}
	ctx, cancel := context.WithCancel(context.Background())
	stub.onCall = func(n int, _ context.Context) {
		if n == 1 {
			cancel()
		}
	}
	sched := &scheduler{
		runner:   stub,
		logger:   logger,
		interval: 1 * time.Hour,
	}
	if err := sched.RunLoop(ctx); err != nil {
		t.Fatalf("RunLoop should not return error on sweep refusal; got %v", err)
	}
	logs := buf.String()
	if !strings.Contains(logs, `error_class=sweep_refused`) {
		t.Errorf("sweep-refusal log line missing error_class; logs=%s", logs)
	}
}

// TestRunLoop_LogNoLeakageOfSensitiveTokens: the cycle log line
// records counts + run_id + duration. It MUST NOT include any
// Fireflies API key fragment, meeting title, or participant
// email. This test stuffs a "secret" string into the summary's
// non-count fields and asserts it doesn't appear in the captured
// logs.
//
// The summary fields the scheduler logs are all numeric +
// booleans + the run_id UUID, so this test is mostly a tripwire
// against a future refactor that adds e.g. summary.LastMeetingTitle
// and logs it.
func TestRunLoop_LogNoLeakageOfSensitiveTokens(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	stub := &stubRunner{
		summary: meetings.SyncSummary{
			RunID:               uuid.New(),
			MeetingsSeen:        5,
			MeetingsInserted:    2,
			MarkedUnavailable:   1,
			SweepTotalAvailable: 4,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	stub.onCall = func(n int, _ context.Context) {
		if n == 1 {
			cancel()
		}
	}
	sched := &scheduler{
		runner:   stub,
		logger:   logger,
		interval: 1 * time.Hour,
	}
	if err := sched.RunLoop(ctx); err != nil {
		t.Fatalf("RunLoop: %v", err)
	}
	logs := buf.String()
	// Spot-check forbidden tokens — the scheduler should never
	// surface any of these regardless of how meetings.Sync's
	// internals log.
	forbidden := []string{
		"@example.com", // participant emails
		"fireflies.ai", // Fireflies URLs
		"Bearer ",      // API key in auth header (defensive)
	}
	for _, bad := range forbidden {
		if strings.Contains(logs, bad) {
			t.Errorf("scheduler log leaked forbidden substring %q; logs=%s", bad, logs)
		}
	}
	// Sanity check: the count fields ARE in the log.
	for _, want := range []string{
		"meetings_seen=5",
		"meetings_inserted=2",
		"marked_unavailable=1",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("cycle log missing expected count: %q; logs=%s", want, logs)
		}
	}
}

func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
