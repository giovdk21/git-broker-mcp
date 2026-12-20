package configui

import (
	"embed"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
)

// pageTemplate is the editor UI: the approved prototype's flow and layout
// (tmp/config-prototype.html), wired to the server endpoints. The initial
// state is embedded as JSON; existing secrets are never part of it.
//
//go:embed page.html
var pageFS embed.FS

var pageTmpl = template.Must(template.ParseFS(pageFS, "page.html"))

// renderPage writes the editor page with the state embedded.
func renderPage(w http.ResponseWriter, st pageState) {
	data, err := json.Marshal(st)
	if err != nil {
		http.Error(w, "render: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// json.Marshal HTML-escapes <, >, & (and U+2028/2029), so the output is
	// safe to embed in a <script> block as a JS literal.
	err = pageTmpl.Execute(w, struct{ StateJSON template.JS }{StateJSON: template.JS(data)})
	if err != nil {
		// The header may already be written; nothing sensible left to do.
		io.WriteString(w, "<!-- render error: "+err.Error()+" -->")
	}
}
