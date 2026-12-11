package app

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestWebhookTriggerQueuesSync verifies that an external system can request
// an immediate sync by POSTing to the webhook endpoint.
//
// This test covers the real webhook handler of the app package.
//
// It sends POST / and asserts 202 Accepted and a "webhook" trigger.
func TestWebhookTriggerQueuesSync(t *testing.T) {
	var got []string
	h := webhookHandler(func(source string) { got = append(got, source) }, log.New(io.Discard, "", 0))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", nil))

	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusAccepted)
	}
	if len(got) != 1 || got[0] != "webhook" {
		t.Fatalf("triggers = %v, want [webhook]", got)
	}
}

// TestWebhookRejectsNonPost verifies that accidental GET requests (for
// example from a browser or a misconfigured probe) do not trigger syncs.
//
// This test covers method validation of the real webhook handler.
//
// It sends GET / and asserts 405 with an Allow: POST header and no trigger.
func TestWebhookRejectsNonPost(t *testing.T) {
	triggered := false
	h := webhookHandler(func(string) { triggered = true }, log.New(io.Discard, "", 0))

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusMethodNotAllowed)
	}
	if got := rr.Header().Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow = %q, want %q", got, http.MethodPost)
	}
	if triggered {
		t.Fatal("GET must not trigger a sync")
	}
}

// TestSleepOrDoneCanceledContext verifies that sleepOrDone returns false
// immediately when the context is already cancelled, without blocking.
//
// This test covers the sleepOrDone utility function in the app package,
// which safely sleeps until a duration elapses or the context is cancelled.
//
// It passes a cancelled context and asserts false is returned without waiting.
func TestSleepOrDoneCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	result := sleepOrDone(ctx, 10*time.Second)
	elapsed := time.Since(start)

	if result != false {
		t.Fatalf("sleepOrDone returned %v, want false for cancelled context", result)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("sleepOrDone took %v, want <100ms when context is already cancelled", elapsed)
	}
}

// TestSleepOrDoneWaitsUntilTimer verifies that sleepOrDone blocks for the
// specified duration when the context is not cancelled.
//
// This test covers the sleepOrDone utility function in the app package.
//
// It passes a valid context with a 50ms sleep duration and asserts at least
// that much time elapses before returning true.
func TestSleepOrDoneWaitsUntilTimer(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	result := sleepOrDone(ctx, 50*time.Millisecond)
	elapsed := time.Since(start)

	if !result {
		t.Fatalf("sleepOrDone returned %v, want true when timer expires normally", result)
	}
	if elapsed < 40*time.Millisecond {
		t.Fatalf("sleepOrDone took %v, want ≥50ms", elapsed)
	}
}
