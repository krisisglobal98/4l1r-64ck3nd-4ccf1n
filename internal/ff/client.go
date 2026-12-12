// Package ff reads the Freight Forwarding service for the completeness check: its own count and total of the
// accounting events it handed over for a day (GET /ff/accounting/summary?date=), with this service's token.
package ff

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"alir.local/acct-service/internal/ledger"
	"alir.local/acct-service/internal/platform/apperr"
	"alir.local/acct-service/internal/svctoken"
)

type Client struct {
	Base   string
	HTTP   *http.Client
	Tokens *svctoken.Source
}

// Summary implements ledger.SummaryReader for source "ff" (other sources answer nothing yet).
func (c Client) Summary(ctx context.Context, tid, source, day string) ([]ledger.SourceSummary, error) {
	if source != "ff" || c.Base == "" {
		return nil, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.Tokens.Token(ctx, tid)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+"/ff/accounting/summary?date="+url.QueryEscape(day), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Tenant-ID", tid)
		res, err := c.HTTP.Do(req)
		if err != nil {
			return nil, &apperr.Error{Status: http.StatusBadGateway, Code: "FF_UNAVAILABLE", Message: "Freight Forwarding tidak dapat dihubungi untuk kontrol kelengkapan."}
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.Tokens.Forget(tid)
			continue
		}
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("ff summary: %d %s", res.StatusCode, string(raw))
		}
		var out []ledger.SourceSummary
		return out, json.Unmarshal(raw, &out)
	}
	return nil, nil
}
