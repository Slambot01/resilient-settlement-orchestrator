package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// testRedis connects to REDIS_HOST:REDIS_PORT (set in CI); skipped when REDIS_HOST is unset.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	host := os.Getenv("REDIS_HOST")
	if host == "" {
		t.Skip("REDIS_HOST not set; skipping Redis test")
	}
	port := os.Getenv("REDIS_PORT")
	if port == "" {
		port = "6379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: host + ":" + port})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

// idemHandler wraps a counting handler; status sets the handler's reply, panics makes it panic once.
func idemHandler(rdb *redis.Client, calls *atomic.Int32, panics *atomic.Bool) http.Handler {
	return Idempotency(rdb)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if panics != nil && panics.CompareAndSwap(true, false) {
			panic("boom")
		}
		time.Sleep(30 * time.Millisecond) // widen the race window
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"ok":true}`))
	}))
}

func idemRequest(h http.Handler, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestIdempotency_ConcurrentSameKeyRunsOnce(t *testing.T) {
	var calls atomic.Int32
	h := idemHandler(testRedis(t), &calls, nil)
	key := uuid.NewString()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); idemRequest(h, "/v1/payments", key, `{"amount":100}`) }()
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("handler ran %d times, want 1", calls.Load())
	}
}

func TestIdempotency_SameKeyOnAnotherEndpointIsNotReplayed(t *testing.T) {
	var calls atomic.Int32
	h := idemHandler(testRedis(t), &calls, nil)
	key := uuid.NewString()

	idemRequest(h, "/v1/payments/p1/capture", key, `{}`)
	idemRequest(h, "/v1/payments/p1/refund", key, `{}`)

	if calls.Load() != 2 {
		t.Fatalf("handler ran %d times, want 2 (capture's response must not answer the refund)", calls.Load())
	}
}

func TestIdempotency_SameKeyDifferentBodyIsRejected(t *testing.T) {
	var calls atomic.Int32
	h := idemHandler(testRedis(t), &calls, nil)
	key := uuid.NewString()

	idemRequest(h, "/v1/payments", key, `{"amount":100}`)
	w := idemRequest(h, "/v1/payments", key, `{"amount":999}`)

	if w.Code != http.StatusUnprocessableEntity || calls.Load() != 1 {
		t.Fatalf("got %d with %d handler runs, want 422 with 1", w.Code, calls.Load())
	}
	if replay := idemRequest(h, "/v1/payments", key, `{"amount":100}`); replay.Code != http.StatusCreated || replay.Header().Get("X-Idempotent-Replayed") != "true" {
		t.Fatalf("same body should replay 201, got %d", replay.Code)
	}
}

func TestIdempotency_PanicReleasesKey(t *testing.T) {
	var calls atomic.Int32
	var panics atomic.Bool
	panics.Store(true)
	h := idemHandler(testRedis(t), &calls, &panics)
	key := uuid.NewString()

	func() {
		defer func() { recover() }()
		idemRequest(h, "/v1/payments", key, `{}`)
	}()
	w := idemRequest(h, "/v1/payments", key, `{}`)

	if w.Code != http.StatusCreated || calls.Load() != 2 {
		t.Fatalf("retry after panic got %d with %d runs, want 201 with 2 (key must not stay 'processing')", w.Code, calls.Load())
	}
}
