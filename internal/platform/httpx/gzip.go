package httpx

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

// minGzip is the smallest answer worth compressing; below it the gzip header costs more than it saves.
const minGzip = 1024

var gzips = sync.Pool{New: func() any { w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed); return w }}

// Gzip compresses JSON and text answers for clients that accept gzip: a master list of thousands of records (Portal
// Master's partners, charges) is megabytes of JSON and a tenth of that compressed. Files (Excel, PDF, images) and
// small answers go as they are. Whether to compress is decided at the first write, from the Content-Type and the
// size the handler declared or wrote.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		gw := &gzipWriter{ResponseWriter: w}
		defer gw.close()
		next.ServeHTTP(gw, r)
	})
}

type gzipWriter struct {
	http.ResponseWriter
	status  int
	decided bool
	zw      *gzip.Writer
	held    []byte // the first bytes, kept until there are enough to decide
}

func compressible(h http.Header) bool {
	if h.Get("Content-Encoding") != "" {
		return false
	}
	ct := h.Get("Content-Type")
	return strings.HasPrefix(ct, "application/json") || strings.HasPrefix(ct, "text/") || strings.HasPrefix(ct, "application/problem+json")
}

func (g *gzipWriter) WriteHeader(code int) {
	if g.status == 0 {
		g.status = code
	}
	// No body (204, 304) or the size is known and small: answer as is at once.
	if code == http.StatusNoContent || code == http.StatusNotModified || !compressible(g.Header()) {
		g.decide(false)
	}
}

func (g *gzipWriter) decide(compress bool) {
	if g.decided {
		return
	}
	g.decided = true
	if g.status == 0 {
		g.status = http.StatusOK
	}
	if compress {
		h := g.Header()
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		g.zw = gzips.Get().(*gzip.Writer)
		g.zw.Reset(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(g.status)
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	if !g.decided {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(b))
		}
		if !compressible(g.Header()) {
			g.decide(false)
		} else {
			g.held = append(g.held, b...)
			if len(g.held) < minGzip {
				return len(b), nil
			}
			g.decide(true)
			held := g.held
			g.held = nil
			if _, err := g.zw.Write(held); err != nil {
				return 0, err
			}
			return len(b), nil
		}
	}
	if g.zw != nil {
		return g.zw.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

// close flushes what is held: a small answer goes uncompressed, a compressed one gets its gzip trailer.
func (g *gzipWriter) close() {
	if !g.decided {
		if g.status == 0 && len(g.held) == 0 {
			return // nothing written: net/http answers 200 with no body itself
		}
		g.decide(false)
	}
	if len(g.held) > 0 {
		_, _ = g.ResponseWriter.Write(g.held)
		g.held = nil
	}
	if g.zw != nil {
		_ = g.zw.Close()
		gzips.Put(g.zw)
		g.zw = nil
	}
}

// Flush sends what is buffered (streamed answers).
func (g *gzipWriter) Flush() {
	if !g.decided && len(g.held) > 0 {
		g.decide(len(g.held) >= minGzip && compressible(g.Header()))
		held := g.held
		g.held = nil
		if g.zw != nil {
			_, _ = g.zw.Write(held)
		} else {
			_, _ = g.ResponseWriter.Write(held)
		}
	}
	if g.zw != nil {
		_ = g.zw.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection.
func (g *gzipWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }
