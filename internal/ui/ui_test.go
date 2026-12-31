package ui

import (
	"encoding/json"
	"io/fs"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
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

var (
	uiText    = regexp.MustCompile(`\bt\('((?:[^'\\]|\\.)*)'`)
	uiCount   = regexp.MustCompile(`\bsome\([^,]+, '([^']*)', '([^']*)'\)`)
	uiForm    = regexp.MustCompile(`'((?:for )?\{0\}[^']*)'`) // chosen first and translated later
	uiNumbers = regexp.MustCompile(`\{\d\}`)
)

// TestJapanese makes sure that no text of the pages lacks its translation, that no
// translation is left over, and that they have the same names and numbers.
func TestJapanese(t *testing.T) {
	app, ja := uiFile(t, "app.js"), uiFile(t, "ja.js")
	first, second, ok := strings.Cut(ja, "export const answers")
	if !ok {
		t.Fatal("ja.js has no answers")
	}
	same := func(en, ja string) {
		a, b := uiNumbers.FindAllString(en, -1), uiNumbers.FindAllString(ja, -1)
		slices.Sort(a)
		slices.Sort(b)
		if ja == "" || !slices.Equal(a, b) {
			t.Errorf("%q does not fit %q", ja, en)
		}
	}
	texts := map[string]bool{}
	for line := range strings.Lines(first) {
		if line = strings.TrimSpace(line); !strings.HasPrefix(line, `"`) {
			continue
		}
		var pair map[string]string
		if err := json.Unmarshal([]byte("{"+strings.TrimSuffix(line, ",")+"}"), &pair); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		for en, ja := range pair {
			if texts[en] {
				t.Errorf("%q is there twice", en)
			}
			texts[en] = true
			same(en, ja)
		}
	}
	used := map[string]bool{}
	for _, re := range []*regexp.Regexp{uiText, uiCount, uiForm} {
		for _, m := range re.FindAllStringSubmatch(app, -1) {
			for _, en := range m[1:] {
				used[en] = true
			}
		}
	}
	for en := range used {
		if !texts[en] {
			t.Errorf("ja.js lacks %q", en)
		}
	}
	for en := range texts {
		if !used[en] {
			t.Errorf("ja.js has %q, which app.js does not use", en)
		}
	}

	// The server must still say what is translated.
	var code strings.Builder
	err := filepath.WalkDir("..", func(name string, d fs.DirEntry, err error) error {
		if err != nil || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") {
			return err
		}
		b, err := os.ReadFile(name)
		code.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for line := range strings.Lines(second) {
		if line = strings.TrimSpace(line); !strings.HasPrefix(line, `["`) {
			continue
		}
		n++
		var pair [2]string
		if err := json.Unmarshal([]byte(strings.TrimSuffix(line, ",")), &pair); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		same(pair[0], pair[1])
		// The code puts sentences together, so words of three are what can be found.
		for _, part := range uiNumbers.Split(pair[0], -1) {
			words := strings.Fields(part)
			found := len(words) == 0
			for i := range words {
				found = found || strings.Contains(code.String(), strings.Join(words[i:min(i+3, len(words))], " "))
			}
			if !found {
				t.Errorf("the server never says %q, which is in %q", part, pair[0])
			}
		}
	}
	if n == 0 {
		t.Error("ja.js has no answers")
	}
}

func uiFile(t *testing.T, name string) string {
	b, err := files.ReadFile("static/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
