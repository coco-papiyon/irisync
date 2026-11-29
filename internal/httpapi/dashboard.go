package httpapi

import (
	"bytes"
	"net/http"
	"strings"
	"time"
)

// Only built dashboard paths are public. API authorization remains independent
// of whether a dashboard is included in the binary.
func publicDashboardPath(r *http.Request) bool {
	return r.URL.EscapedPath() == "/" || strings.HasPrefix(r.URL.EscapedPath(), "/assets/")
}

func dashboard(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	data, err := dashboardFiles.ReadFile("dashboard-dist/" + name)
	if err != nil {
		writeProblem(w, http.StatusNotFound, "not_found", "Endpoint not found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeProblem(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
