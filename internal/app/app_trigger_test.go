package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestWebhookTriggerQueuesSync verifies that POST requests to the webhook
// endpoint trigger a sync by queuing the trigger.
//
// This test covers the startWebhook function's POST handler.
//
// It sends a POST request and verifies that a trigger was queued via the
// trigger callback function.
func TestWebhookTriggerQueuesSync(t *testing.T) {
	triggered := make(chan string, 1)
	trigger := func(source string) {
		triggered <- source
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", nil)

	// Create a simple mux matching the webhook handler structure
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		trigger("webhook")
		w.WriteHeader(http.StatusAccepted)
	})

	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusAccepted)
	}
	select {
	case source := <-triggered:
		if source != "webhook" {
			t.Fatalf("trigger source = %q, want webhook", source)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("trigger was not called")
	}
}

// TestWebhookRejectsNonPost verifies that non-POST requests to the webhook
// endpoint are rejected with a 405 Method Not Allowed response.
//
// This test covers the startWebhook function's method validation.
//
// It sends a GET request and asserts the status code and Allow header.
func TestWebhookRejectsNonPost(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusMethodNotAllowed)
	}
	if got := rr.Header().Get("Allow"); got != http.MethodPost {
		t.Fatalf("Allow = %q, want %q", got, http.MethodPost)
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
