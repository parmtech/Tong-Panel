package main

import (
	"embed"
	"github.com/parmtech/tong-panel/internal/api"
	"io/fs"
	"net/http"
)

//go:embed ui/*
var assets embed.FS

func publicHandler(core *api.Server) http.Handler {
	mux := http.NewServeMux()
	handler := core.Handler()
	mux.Handle("/healthz", handler)
	mux.Handle("/readyz", handler)
	mux.Handle("/api/", handler)
	// The first-login / MFA-reset setup surface lives on the same
	// api handler (registered only when Server.Setup is configured;
	// a server without it answers 404 there, exactly as for the
	// nonexistent login routes). Without this mount the production
	// daemon would serve the panel but never the setup acts, and the
	// installer-issued bootstrap secret would have no endpoint to be
	// presented to.
	mux.Handle("/setup/", handler)
	root, _ := fs.Sub(assets, "ui")
	static := http.FileServer(http.FS(root))
	uiStatic := http.StripPrefix("/ui/", static)
	mux.HandleFunc("/ui/panel-status.mjs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		uiStatic.ServeHTTP(w, r)
	})
	mux.HandleFunc("/ui/site-preview.mjs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		uiStatic.ServeHTTP(w, r)
	})
	mux.HandleFunc("/ui/my-jobs.mjs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		uiStatic.ServeHTTP(w, r)
	})
	mux.HandleFunc("/ui/sites-list.mjs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		uiStatic.ServeHTTP(w, r)
	})
	mux.Handle("/ui/", uiStatic)
	mux.HandleFunc("/ui/acme-preflight.mjs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		uiStatic.ServeHTTP(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", 405)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; object-src 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeFileFS(w, r, assets, "ui/index.html")
	})
	return mux
}
