package dashboard

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesSelfContainedPage(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler("status", "botapi")(rec, httptest.NewRequest("GET", "/admin/dashboard", nil))

	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	body := rec.Body.String()
	if strings.Contains(body, "__TGGW_") {
		t.Fatal("unreplaced placeholder left in page")
	}
	if !strings.Contains(body, `const STATUS_URL = "status";`) {
		t.Fatal("status URL not injected")
	}
	// air-gapped: nothing may be pulled from another origin
	for _, bad := range []string{"<script src", "<link ", `src="http`, `href="http`, "@import"} {
		if strings.Contains(body, bad) {
			t.Errorf("page references an external asset (%q)", bad)
		}
	}
}
