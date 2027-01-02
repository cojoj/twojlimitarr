package adapter

import (
	"embed"
	"net/http"
)

//go:embed web/*
var workspace embed.FS

func servePage(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != "GET" {
		return false
	}
	var file, kind string
	switch r.URL.Path {
	case "/":
		file, kind = "index.html", "text/html; charset=utf-8"
	case "/fetchbay.css":
		file, kind = "fetchbay.css", "text/css"
	case "/fetchbay.js":
		file, kind = "fetchbay.js", "text/javascript"
	default:
		return false
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	data, err := workspace.ReadFile("web/" + file)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	send(w, 200, data, kind)
	return true
}
