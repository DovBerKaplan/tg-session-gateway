// Package dashboard serves the read-only operator dashboard: one static
// HTML page (embedded, no external assets, works air-gapped) that polls
// the plane's existing admin status route with the admin secret and
// draws session state, active FLOOD_WAITs and queue depth.
//
// The page itself carries no data and no secret, so it is served
// without auth; every number it shows comes from the admin-authed
// status route. It never calls a write route.
package dashboard

import (
	_ "embed"
	"net/http"
	"strings"
)

//go:embed index.html
var page string

// placeholders replaced once per Handler.
const (
	statusPlaceholder = "__TGGW_STATUS_URL__"
	planePlaceholder  = "__TGGW_PLANE__"
)

// Handler returns the GET handler for the dashboard page. statusPath
// is the plane's admin status route ("/admin/status" or
// "/v1/admin/status"); plane is a display label ("botapi"/"mtproto").
func Handler(statusPath, plane string) http.HandlerFunc {
	body := []byte(strings.NewReplacer(
		statusPlaceholder, statusPath,
		planePlaceholder, plane,
	).Replace(page))
	return func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// self-contained page: inline script/style only, fetches only
		// same-origin, nothing loaded from anywhere else.
		h.Set("Content-Security-Policy",
			"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; "+
				"connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		_, _ = w.Write(body)
	}
}
