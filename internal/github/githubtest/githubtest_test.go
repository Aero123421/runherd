package githubtest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGenerateJITRejectsIncompleteRegistrations(t *testing.T) {
	for _, body := range []string{"", `{"name":"interrupted"`, `{}`, `{"name":"partial","workFolder":42}`} {
		s := &Server{Server: &httptest.Server{URL: "https://example.com"}, runners: make(map[int]*runner)}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/generatejitconfig", strings.NewReader(body))
		s.generateJIT(rec, req, &set{})
		if rec.Code != http.StatusBadRequest || len(s.runners) != 0 {
			t.Errorf("body %q returned %d and registered %q", body, rec.Code, s.Runners())
		}
	}
}
