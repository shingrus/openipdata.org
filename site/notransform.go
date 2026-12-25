package main

import (
	"net/http"
	"strings"
)

// Every HTML answer carries "no-transform" in its Cache-Control: Cloudflare
// then adds no script to the page and passes the origin's compression (nginx)
// through unchanged. It is added here, around the whole server, and nowhere else.

// noTransform wraps the server for the real listener (main.go).
type noTransform struct{ next http.Handler }

func (n noTransform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	nw := &noTransformWriter{ResponseWriter: w}
	n.next.ServeHTTP(nw, r)
	nw.mark(http.StatusOK) // a handler that wrote nothing: net/http sends the headers now
}

type noTransformWriter struct {
	http.ResponseWriter
	done bool // the final headers were looked at
}

// mark changes the header once, before it is sent. Redirects stay as they are;
// a 304 must repeat the Cache-Control of its 200, so the handler names the type
// there too (net/http does not send Content-Type with a 304).
func (w *noTransformWriter) mark(code int) {
	if w.done || code < http.StatusOK { // 1xx: the final headers are still to come
		return
	}
	w.done = true
	if code >= 300 && code < 400 && code != http.StatusNotModified {
		return
	}
	h := w.Header()
	if !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
		return
	}
	if v := h["Cache-Control"]; len(v) > 0 {
		v[len(v)-1] = withNoTransform(v[len(v)-1])
		return
	}
	h.Set("Cache-Control", "no-transform")
}

// withNoTransform appends the directive; the site's own values are constants,
// so a request builds no string.
func withNoTransform(cache string) string {
	const nt = ", no-transform"
	switch cache {
	case asnCache:
		return asnCache + nt
	case edgeCache:
		return edgeCache + nt
	case lookupCache:
		return lookupCache + nt
	case "no-store":
		return "no-store" + nt
	case "private, no-store":
		return "private, no-store" + nt
	}
	return cache + nt
}

func (w *noTransformWriter) WriteHeader(code int) {
	w.mark(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *noTransformWriter) Write(b []byte) (int, error) {
	w.mark(http.StatusOK)
	return w.ResponseWriter.Write(b)
}

// Flush sends the headers too, so they are marked first.
func (w *noTransformWriter) Flush() {
	w.mark(http.StatusOK)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap is for http.ResponseController.
func (w *noTransformWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// serverWriter is net/http's own writer. http.MaxBytesReader needs it: it tells
// the server to close the connection after a body over the limit through an
// unexported method, which a wrapper cannot pass on.
func serverWriter(w http.ResponseWriter) http.ResponseWriter {
	if n, ok := w.(*noTransformWriter); ok {
		return n.ResponseWriter
	}
	return w
}
