package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetryDefaultsAndFinalStatus(t *testing.T) {
	c := NewClient(Options{})
	if c.client.RetryWaitMin != time.Second || c.client.RetryWaitMax != 30*time.Second || c.client.RetryMax != 4 {
		t.Fatal("expected second-based retry defaults")
	}
	m := NewClient(Options{MinBackoff: 2, MaxBackoff: 6})
	if m.client.RetryWaitMin != 2*time.Second || m.client.RetryWaitMax != 6*time.Second {
		t.Fatal("backoff overrides changed")
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "private data", http.StatusServiceUnavailable)
	}))
	defer s.Close()
	c = NewClient(Options{Uri: s.URL})
	c.client.RetryWaitMin = 0
	err := c.doRequest(context.Background(), "GET", "/test", nil, nil)
	if !errors.Is(err, statusError(http.StatusServiceUnavailable)) || !strings.Contains(err.Error(), "5 attempt") || strings.Contains(err.Error(), "private data") {
		t.Fatalf("unexpected final error: %v", err)
	}
}

func TestGuardNoRedirectOrWriteReplay(t *testing.T) {
	var sent, checks atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		if r.Method == "GET" {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "{}" {
			t.Errorf("missing request payload: %q, %v", body, err)
		}
		http.Error(w, "unknown result", http.StatusServiceUnavailable)
	}))
	defer s.Close()
	transport := s.Client().Transport.(*http.Transport).Clone()
	lost := errors.New("lost MASTER")
	c, err := NewGuardedClient(Options{Uri: s.URL}, transport, func(context.Context) error {
		if checks.Add(1) > 1 {
			return lost
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.doRequest(context.Background(), "GET", "/read", nil, nil); !errors.Is(err, statusError(http.StatusTemporaryRedirect)) {
		t.Fatal(err)
	}
	if err = c.doRequest(context.Background(), "POST", "/set", map[string]string{}, nil); !errors.Is(err, statusError(http.StatusServiceUnavailable)) {
		t.Fatal(err)
	}
	if err = c.doRequest(context.Background(), "POST", "/reconfigure", nil, nil); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	if sent.Load() != 2 || checks.Load() != 2 {
		t.Fatalf("requests %d, checks %d", sent.Load(), checks.Load())
	}
}
