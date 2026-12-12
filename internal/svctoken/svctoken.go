// Package svctoken gets this service's own token from the Authentication service, one company at a time (POST
// /internal/service-token, header X-Service-Secret), and keeps it until shortly before it runs out. Accounting
// reads Portal Master (masters, number patterns, parameters), marks books open, asks the source modules for their
// completeness summary and sends notifications with it, also in background work where there is no caller.
package svctoken

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"alir.local/acct-service/internal/platform/apperr"
)

// Source asks for and keeps the tokens.
type Source struct {
	AuthURL string // e.g. http://localhost:8083
	Secret  string
	HTTP    *http.Client
	Now     func() time.Time // tests; default time.Now

	mu     sync.Mutex
	tokens map[string]cached
}

type cached struct {
	token string
	until time.Time
}

// margin: a token is asked for again this long before it runs out (a request may take a while).
const margin = 30 * time.Second

// ErrNotConfigured: the service has no secret (ACCT_SERVICE_SECRET).
var ErrNotConfigured = &apperr.Error{Status: http.StatusServiceUnavailable, Code: "SERVICE_TOKEN_UNAVAILABLE",
	Message: "Accounting belum terhubung ke layanan lain (token layanan belum diatur: ACCT_SERVICE_SECRET)."}

func unavailable() error {
	return &apperr.Error{Status: http.StatusServiceUnavailable, Code: "SERVICE_TOKEN_UNAVAILABLE",
		Message: "Token layanan Accounting tidak dapat diambil dari Authentication; coba lagi sebentar."}
}

func (s *Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	// The wall clock: Go's monotonic clock stops while the machine sleeps (macOS), so a token kept across a sleep would
	// look valid long after it ran out.
	return time.Now().Round(0)
}

// Forget drops the kept token of tenantID (the target refused it); the next Token asks Authentication again.
func (s *Source) Forget(tenantID string) {
	s.mu.Lock()
	delete(s.tokens, tenantID)
	s.mu.Unlock()
}

// Token is the service's token in the company tenantID.
func (s *Source) Token(ctx context.Context, tenantID string) (string, error) {
	if s.Secret == "" || s.AuthURL == "" {
		return "", ErrNotConfigured
	}
	s.mu.Lock()
	if c, ok := s.tokens[tenantID]; ok && s.now().Before(c.until) {
		s.mu.Unlock()
		return c.token, nil
	}
	s.mu.Unlock()
	body, _ := json.Marshal(map[string]string{"service": "acct", "tenantId": tenantID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.AuthURL+"/internal/service-token", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Secret", s.Secret)
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", unavailable()
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK {
		return "", unavailable()
	}
	var out struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int    `json:"expiresIn"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" || out.ExpiresIn <= 0 {
		return "", unavailable()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = map[string]cached{}
	}
	s.tokens[tenantID] = cached{token: out.AccessToken, until: s.now().Add(time.Duration(out.ExpiresIn)*time.Second - margin)}
	return out.AccessToken, nil
}
