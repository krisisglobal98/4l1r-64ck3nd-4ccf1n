package httpx

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(t *testing.T, accept string, h http.HandlerFunc) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if accept != "" {
		req.Header.Set("Accept-Encoding", accept)
	}
	rec := httptest.NewRecorder()
	Gzip(h).ServeHTTP(rec, req)
	res := rec.Result()
	body := io.Reader(res.Body)
	if res.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		body = zr
	}
	b, _ := io.ReadAll(body)
	return res, string(b)
}

func TestGzip(t *testing.T) {
	big := `{"items":[` + strings.Repeat(`{"code":"MMB0001","name":"PT CONTOH"},`, 500) + `{}]}`
	jsonOf := func(s string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, s)
		}
	}
	cases := []struct {
		name, accept string
		h            http.HandlerFunc
		want         string
		gz           bool
		status       int
	}{
		{"big JSON, gzip accepted", "gzip, br", jsonOf(big, 200), big, true, 200},
		{"big JSON, no gzip asked", "", jsonOf(big, 200), big, false, 200},
		{"small JSON", "gzip", jsonOf(`{"ok":true}`, 200), `{"ok":true}`, false, 200},
		{"big error JSON keeps its status", "gzip", jsonOf(big, 422), big, true, 422},
		{"file stays as is", "gzip", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
			_, _ = io.WriteString(w, strings.Repeat("x", 5000))
		}, strings.Repeat("x", 5000), false, 200},
		{"no content", "gzip", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }, "", false, 204},
		{"written in pieces", "gzip", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			for i := 0; i < len(big); i += 100 {
				_, _ = io.WriteString(w, big[i:min(i+100, len(big))])
			}
		}, big, true, 200},
	}
	for _, c := range cases {
		res, body := serve(t, c.accept, c.h)
		if gz := res.Header.Get("Content-Encoding") == "gzip"; gz != c.gz {
			t.Errorf("%s: gzip %v, want %v", c.name, gz, c.gz)
		}
		if res.StatusCode != c.status {
			t.Errorf("%s: status %d, want %d", c.name, res.StatusCode, c.status)
		}
		if body != c.want {
			t.Errorf("%s: body differs (%d bytes, want %d)", c.name, len(body), len(c.want))
		}
	}
}
