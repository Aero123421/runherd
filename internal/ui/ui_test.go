package ui

import (
	"io/fs"
	"net/http/httptest"
	"path"
	"regexp"
	"strings"
	"testing"
)

// TestFiles makes sure that the interface works under the Content-Security-Policy
// that the server sends: no code or style inside of the page and nothing from
// elsewhere. It must not build HTML out of text either.
func TestFiles(t *testing.T) {
	refs := regexp.MustCompile(`(?:href|src)="(/[^"]*)"`)
	err := fs.WalkDir(files, "static", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(name)
		text := string(b)
		var never []string
		switch path.Ext(name) {
		case ".html":
			never = []string{"<style", " style=", " onclick=", "<script>", "http:", "https:"}
			for _, m := range refs.FindAllStringSubmatch(text, -1) {
				w := httptest.NewRecorder()
				Handler().ServeHTTP(w, httptest.NewRequest("GET", m[1], nil))
				if w.Code != 200 {
					t.Errorf("%s mentions %s, which is not there", name, m[1])
				}
			}
		case ".js":
			never = []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "import("}
		case ".css":
			never = []string{"@import", "url("}
		}
		for _, n := range never {
			if strings.Contains(text, n) {
				t.Errorf("%s contains %q", name, n)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
