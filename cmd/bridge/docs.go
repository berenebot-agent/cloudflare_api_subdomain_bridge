package main

import (
	"bytes"
	"embed"
	"net/http"
)

//go:embed openapi.json docs.html
var docsFS embed.FS

func serveSpec(w http.ResponseWriter) {
	b, _ := docsFS.ReadFile("openapi.json")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

// serveDocs serves the API reference. The administrator sign-in link is only
// shown when /admin is served on the same listener: with a dedicated
// BRIDGE_ADMIN_PORT the API listener rejects every /admin route, so the link
// would be a dead end.
func serveDocs(w http.ResponseWriter, adminHere bool) {
	b, _ := docsFS.ReadFile("docs.html")
	if adminHere {
		b = bytes.Replace(b, []byte(`id="admin-link" href="/admin" hidden`), []byte(`id="admin-link" href="/admin"`), 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Write(b)
}
