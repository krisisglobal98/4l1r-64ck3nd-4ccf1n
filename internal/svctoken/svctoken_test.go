package svctoken

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestToken(t *testing.T) {
	var calls atomic.Int32
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if r.URL.Path != "/internal/service-token" || r.Header.Get("X-Service-Secret") != "rahasia" || b["service"] != "acct" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "tok-" + b["tenantId"], "expiresIn": 300})
	}))
	defer auth.Close()
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	s := &Source{AuthURL: auth.URL, Secret: "rahasia", Now: func() time.Time { return now }}
	ctx := context.Background()

	if tok, err := s.Token(ctx, "a"); err != nil || tok != "tok-a" {
		t.Fatalf("first: %q %v", tok, err)
	}
	if _, _ = s.Token(ctx, "a"); calls.Load() != 1 {
		t.Fatalf("kept: %d calls", calls.Load())
	}
	if tok, _ := s.Token(ctx, "b"); tok != "tok-b" || calls.Load() != 2 {
		t.Fatalf("per company: %q %d", tok, calls.Load())
	}
	now = now.Add(271 * time.Second) // within 30 s of the end: asked again
	if _, _ = s.Token(ctx, "a"); calls.Load() != 3 {
		t.Fatalf("renewed: %d calls", calls.Load())
	}

	if _, err := (&Source{AuthURL: auth.URL, Secret: "salah"}).Token(ctx, "a"); err == nil {
		t.Fatal("wrong secret accepted")
	}
	if _, err := (&Source{AuthURL: auth.URL}).Token(ctx, "a"); err != ErrNotConfigured {
		t.Fatalf("no secret: %v", err)
	}
}
