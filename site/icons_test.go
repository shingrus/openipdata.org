package main

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"net/http"
	"strings"
	"testing"
)

// The icon files: right type and bytes, HEAD without a body, other methods 405.
func TestIconFiles(t *testing.T) {
	s := fixtureServer(t)
	for p, want := range map[string]struct {
		typ  string
		body []byte
	}{
		"/favicon.ico":                      {"image/x-icon", faviconICO},
		"/favicon.svg":                      {"image/svg+xml", faviconSVG},
		"/favicon-192.png":                  {"image/png", faviconPNG},
		"/apple-touch-icon.png":             {"image/png", touchIcon},
		"/apple-touch-icon-precomposed.png": {"image/png", touchIcon},
	} {
		w := get(s, "GET", p)
		h := w.Header()
		if w.Code != 200 || h.Get("Content-Type") != want.typ || !bytes.Equal(w.Body.Bytes(), want.body) || len(want.body) == 0 ||
			h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != "default-src 'none'" ||
			h.Get("Content-Length") == "" || !strings.HasPrefix(h.Get("Cache-Control"), "public, max-age=") {
			t.Errorf("GET %s: %d %v", p, w.Code, h)
		}
		w = get(s, "HEAD", p)
		if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Type") != want.typ {
			t.Errorf("HEAD %s: %d %d bytes %v", p, w.Code, w.Body.Len(), w.Header())
		}
		w = get(s, "POST", p)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("POST %s: %d %v", p, w.Code, w.Header())
		}
	}
	if img, err := png.Decode(bytes.NewReader(faviconPNG)); err != nil || img.Bounds().Dx() != 192 || img.Bounds().Dy() != 192 {
		t.Errorf("favicon-192.png: not a 192x192 PNG: %v", err)
	}
	if !bytes.HasPrefix(faviconSVG, []byte("<svg")) || !bytes.Contains(faviconSVG, []byte("viewBox")) {
		t.Errorf("favicon.svg is not an SVG: %.40q", faviconSVG)
	}
}

// favicon.ico holds 16, 32 and 48 px frames, each a PNG of that size.
func TestFaviconICO(t *testing.T) {
	b := faviconICO
	if len(b) < 6 || binary.LittleEndian.Uint16(b[0:]) != 0 || binary.LittleEndian.Uint16(b[2:]) != 1 {
		t.Fatalf("not an ICO header: %x", b[:min(len(b), 6)])
	}
	n := int(binary.LittleEndian.Uint16(b[4:]))
	var sizes []int
	for i := 0; i < n; i++ {
		e := b[6+16*i : 6+16*(i+1)]
		w, h := int(e[0]), int(e[1])
		size, off := int(binary.LittleEndian.Uint32(e[8:])), int(binary.LittleEndian.Uint32(e[12:]))
		if off < 0 || size <= 0 || off+size > len(b) {
			t.Fatalf("entry %d: bad range %d+%d of %d", i, off, size, len(b))
		}
		img, err := png.Decode(bytes.NewReader(b[off : off+size]))
		if err != nil || img.Bounds().Dx() != w || img.Bounds().Dy() != h || w != h {
			t.Errorf("entry %d: %dx%d header, frame %v %v", i, w, h, err, img)
		}
		sizes = append(sizes, w)
	}
	if len(sizes) != 3 || sizes[0] != 16 || sizes[1] != 32 || sizes[2] != 48 {
		t.Errorf("ICO sizes %v, want [16 32 48]", sizes)
	}
}

// The MCP host serves the favicon files for MCP clients and favicon services.
func TestIconsOnMCPHost(t *testing.T) {
	s := mcpServer(t)
	for p, want := range map[string][]byte{"/favicon.ico": faviconICO, "/favicon.svg": faviconSVG, "/favicon-192.png": faviconPNG} {
		w := mcpReq(s, "GET", "https://mcp.openipdata.org"+p)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), want) {
			t.Errorf("mcp host %s: %d %d bytes", p, w.Code, w.Body.Len())
		}
	}
	for _, p := range []string{"/", "/favicon.png", "/robots.txt", "/mcp/x"} {
		if w := mcpReq(s, "GET", "https://mcp.openipdata.org"+p); w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("mcp host %s: %d %v", p, w.Code, w.Header())
		}
	}
}

// serverInfo names the two icons, served by the MCP host itself.
func TestMcpServerInfoIcons(t *testing.T) {
	s := mcpServer(t)
	res := mcpJSON(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`))["result"].(map[string]any)
	icons, _ := res["serverInfo"].(map[string]any)["icons"].([]any)
	want := []struct{ src, typ, size string }{
		{"https://mcp.openipdata.org/favicon-192.png", "image/png", "192x192"},
		{"https://mcp.openipdata.org/favicon.svg", "image/svg+xml", "any"},
	}
	if len(icons) != len(want) {
		t.Fatalf("icons: %v", icons)
	}
	for i, w := range want {
		ic := icons[i].(map[string]any)
		sz, _ := ic["sizes"].([]any)
		if ic["src"] != w.src || ic["mimeType"] != w.typ || len(sz) != 1 || sz[0] != w.size {
			t.Errorf("icon %d: %v, want %v", i, ic, w)
		}
	}
}

// Every kind of page links the favicon files and carries no data: favicon.
func TestFaviconLinksOnEveryPage(t *testing.T) {
	s := mcpServer(t)
	pages := 0
	for _, p := range []string{"/", "/?203.0.113.9", "/api", "/mcp", "/download", "/status", "/blog", "/as64500", "/prefix/203.0.113.0/24", "/bulk-ip-lookup", "/nonexistent-page"} {
		w := get(s, "GET", p)
		b := w.Body.String()
		if !strings.Contains(b, "<html") {
			continue // a plain answer, no page
		}
		pages++
		for _, x := range []string{`<link rel="icon" href="/favicon.svg" type="image/svg+xml">`, `<link rel="icon" href="/favicon-192.png" type="image/png" sizes="192x192">`} {
			if !strings.Contains(b, x) {
				t.Errorf("%s (%d) lacks %s", p, w.Code, x)
			}
		}
		if strings.Contains(b, "data:image/svg") {
			t.Errorf("%s has a data:image/svg URI", p)
		}
	}
	if pages < 8 {
		t.Errorf("only %d pages checked", pages)
	}
}
