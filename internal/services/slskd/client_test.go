package slskd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsTransient(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&APIError{Status: 409, Body: "must be connected and logged in"}, true},
		{&APIError{Status: 429}, true},
		{&APIError{Status: 503}, true},
		{&APIError{Status: 400}, false},
		{&APIError{Status: 404}, false},
		{errors.New("dial tcp: connect: connection refused"), true},
		{errors.New("decode: bad json"), false},
		{nil, false},
	}
	for _, c := range cases {
		if got := IsTransient(c.err); got != c.want {
			t.Errorf("IsTransient(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestStartSearchSerializesAndRetriesBusy(t *testing.T) {
	var inFlight, maxInFlight, calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			m := maxInFlight.Load()
			if cur <= m || maxInFlight.CompareAndSwap(m, cur) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		if n == 1 { // first call: slskd busy
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("Only one concurrent operation is permitted"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "s"})
	}))
	defer ts.Close()

	c := NewClient(ts.URL, "k")
	c.searchGap = time.Millisecond
	c.searchBackoffs = []time.Duration{time.Millisecond}

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.StartSearch(context.Background(), "q")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if maxInFlight.Load() != 1 {
		t.Errorf("searches ran concurrently (max in flight %d)", maxInFlight.Load())
	}
	if calls.Load() != 4 {
		t.Errorf("expected 4 calls (1 busy retry + 3 searches), got %d", calls.Load())
	}
}

func TestStartSearchDoesNotRetryDisconnected(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusConflict)
	}))
	defer ts.Close()
	c := NewClient(ts.URL, "k")
	c.searchGap = 0
	_, err := c.StartSearch(context.Background(), "q")
	if !IsTransient(err) || calls.Load() != 1 {
		t.Fatalf("expected one transient 409, got err=%v calls=%d", err, calls.Load())
	}
}
