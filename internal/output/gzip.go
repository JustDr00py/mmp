package output

import (
	"compress/gzip"
	"net/http"
	"strings"
	"sync"
)

var gzipWriters = sync.Pool{New: func() any {
	zw, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
	return zw
}}

// gzipJSON is a ResponseWriter that gzips JSON bodies for a client that
// accepts gzip. Bodies already encoded (the cached VOD lists) and any
// other content type pass through as written.
type gzipJSON struct {
	http.ResponseWriter
	decided bool
	zw      *gzip.Writer
}

// withGzipJSON wraps w for r; close must run when the handler is done.
func withGzipJSON(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	if !acceptsGzip(r.Header.Get("Accept-Encoding")) || r.Method == http.MethodHead {
		return w, func() {}
	}
	g := &gzipJSON{ResponseWriter: w}
	return g, g.close
}

func (g *gzipJSON) decide() {
	if g.decided {
		return
	}
	g.decided = true
	h := g.Header()
	if h.Get("Content-Encoding") != "" || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		return
	}
	h.Set("Content-Encoding", "gzip")
	h.Del("Content-Length")
	h.Add("Vary", "Accept-Encoding")
	g.zw = gzipWriters.Get().(*gzip.Writer)
	g.zw.Reset(g.ResponseWriter)
}

func (g *gzipJSON) WriteHeader(code int) {
	if code == http.StatusNoContent || code == http.StatusNotModified {
		g.decided = true
	}
	g.decide()
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipJSON) Write(p []byte) (int, error) {
	g.decide()
	if g.zw != nil {
		return g.zw.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the connection.
func (g *gzipJSON) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *gzipJSON) close() {
	if g.zw == nil {
		return
	}
	_ = g.zw.Close()
	g.zw.Reset(nil)
	gzipWriters.Put(g.zw)
	g.zw = nil
}
