// Package web serves the local dashboard and onboarding UI from files embedded in the binary.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"os"
)

//go:embed ui
var files embed.FS

func Handler() http.Handler {
	var fsHandler http.Handler
	if dir := os.Getenv("LANDLINE_UI_DIR"); dir != "" {
		fsHandler = http.FileServer(http.Dir(dir))
	} else {
		sub, _ := fs.Sub(files, "ui")
		fsHandler = http.FileServer(http.FS(sub))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		fsHandler.ServeHTTP(w, r)
	})
}
