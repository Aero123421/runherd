package cacheindex

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const exampleSecret = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"

// TestVerifyExample uses the example from Amazon's documentation.
func TestVerifyExample(t *testing.T) {
	r := &api.ObjectRequest{
		Method: "GET", Host: "examplebucket.s3.amazonaws.com", Path: "/test.txt",
		RawQuery: "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404",
	}
	k := S3Key{ID: "AKIAIOSFODNN7EXAMPLE", Secret: exampleSecret}
	if err := k.Verify(r, time.Date(2013, 5, 24, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Error(err)
	}
}

// recorded returns requests that minio-go 7.0.98 and aws-sdk-go-v2 1.49.1 have
// signed when called the way gitlab-runner's cache adapters call them.
func recorded(t *testing.T) (out []*api.ObjectRequest) {
	t.Helper()
	f, err := os.Open("testdata/presigned.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for lines := bufio.NewScanner(f); lines.Scan(); {
		var l struct{ Request api.ObjectRequest }
		if err := json.Unmarshal(lines.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		out = append(out, &l.Request)
	}
	return out
}

// signedAt returns when a request was signed.
func signedAt(t *testing.T, r *api.ObjectRequest) time.Time {
	t.Helper()
	q, _ := url.ParseQuery(r.RawQuery)
	at, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestVerifyRecorded(t *testing.T) {
	k := S3Key{ID: "runherd-example", Secret: exampleSecret}
	all := recorded(t)
	for _, r := range all {
		if err := k.Verify(r, signedAt(t, r)); err != nil {
			t.Errorf("%s %s: %v", r.Method, r.RawQuery, err)
		}
		project, key, err := Object(r.Path)
		if err != nil || project != "runner/t1_abcdef/project/42" || key != "deps äö+&=~*'(1)-protected" {
			t.Errorf("%s belongs to %q, %q, %v", r.Path, project, key, err)
		}
	}
	if len(all) != 7 {
		t.Errorf("%d requests", len(all))
	}
}

func TestVerifyTampered(t *testing.T) {
	k := S3Key{ID: "runherd-example", Secret: exampleSecret}
	all := recorded(t)
	good := all[len(all)-1] // the PUT of aws-sdk-go-v2
	at := signedAt(t, good)
	query := func(r *api.ObjectRequest, old, new string) {
		if !strings.Contains(r.RawQuery, old) {
			t.Fatalf("the query has no %s", old)
		}
		r.RawQuery = strings.Replace(r.RawQuery, old, new, 1)
	}
	// resign makes a request that whoever holds the key could have signed.
	resign := func(r *api.ObjectRequest) {
		q, err := url.ParseQuery(r.RawQuery)
		if err != nil {
			t.Fatal(err)
		}
		r.RawQuery = canonicalQuery(q) + "&X-Amz-Signature=" + hex.EncodeToString(k.signature(r, q))
	}
	for name, tt := range map[string]struct {
		change func(r *api.ObjectRequest)
		now    time.Duration
		ok     bool
	}{
		"untouched":                  {func(r *api.ObjectRequest) {}, 0, true},
		"header without a signature": {func(r *api.ObjectRequest) { r.Header["last-modified"] = "today" }, 0, true},
		"parameters in another order": {func(r *api.ObjectRequest) {
			query(r, "x-id=PutObject&", "")
			r.RawQuery = "x-id=PutObject&" + r.RawQuery
		}, 0, true},
		"signed again":               {resign, 0, true},
		"other method":               {func(r *api.ObjectRequest) { r.Method = "GET" }, 0, false},
		"other project":              {func(r *api.ObjectRequest) { r.Path = strings.Replace(r.Path, "project/42", "project/43", 1) }, 0, false},
		"other encoding of the path": {func(r *api.ObjectRequest) { r.Path = strings.Replace(r.Path, "/deps", "%2Fdeps", 1) }, 0, false},
		"path that leads elsewhere":  {func(r *api.ObjectRequest) { r.Path += "/../other" }, 0, false},
		"other host":                 {func(r *api.ObjectRequest) { r.Host = "example.com" }, 0, false},
		"other signed header":        {func(r *api.ObjectRequest) { r.Header["x-amz-meta-cachekey"] = "x" }, 0, false},
		"signed header missing":      {func(r *api.ObjectRequest) { delete(r.Header, "content-type") }, 0, false},
		"longer life":                {func(r *api.ObjectRequest) { query(r, "X-Amz-Expires=3600", "X-Amz-Expires=604800") }, 0, false},
		"longer life, twice":         {func(r *api.ObjectRequest) { r.RawQuery = "X-Amz-Expires=604800&" + r.RawQuery }, 0, false},
		"other date":                 {func(r *api.ObjectRequest) { query(r, "X-Amz-Date=2026", "X-Amz-Date=2027") }, 0, false},
		"more parameters":            {func(r *api.ObjectRequest) { r.RawQuery += "&versionId=1" }, 0, false},
		"fewer parameters":           {func(r *api.ObjectRequest) { query(r, "x-id=PutObject&", "") }, 0, false},
		"fewer signed headers":       {func(r *api.ObjectRequest) { query(r, "%3Bx-amz-meta-cachekey", "") }, 0, false},
		"host not signed":            {func(r *api.ObjectRequest) { query(r, "%3Bhost%3B", "%3B"); resign(r) }, 0, false},
		"other access key":           {func(r *api.ObjectRequest) { query(r, "runherd-example", "someone"); resign(r) }, 0, false},
		"other service":              {func(r *api.ObjectRequest) { query(r, "%2Fs3%2F", "%2Fsts%2F"); resign(r) }, 0, false},
		"key of another day":         {func(r *api.ObjectRequest) { query(r, "example%2F2026", "example%2F2025"); resign(r) }, 0, false},
		"other algorithm":            {func(r *api.ObjectRequest) { query(r, "HMAC-SHA256", "HMAC-SHA1"); resign(r) }, 0, false},
		"no signature":               {func(r *api.ObjectRequest) { r.RawQuery, _, _ = strings.Cut(r.RawQuery, "&X-Amz-Signature") }, 0, false},
		"empty signature": {func(r *api.ObjectRequest) {
			r.RawQuery, _, _ = strings.Cut(r.RawQuery, "Signature=")
			r.RawQuery += "Signature="
		}, 0, false},
		"nothing at all":             {func(r *api.ObjectRequest) { r.RawQuery = "" }, 0, false},
		"broken query":               {func(r *api.ObjectRequest) { r.RawQuery += "&%zz" }, 0, false},
		"more than a week":           {func(r *api.ObjectRequest) { query(r, "Expires=3600", "Expires=604801"); resign(r) }, 0, false},
		"a week":                     {func(r *api.ObjectRequest) { query(r, "Expires=3600", "Expires=604800"); resign(r) }, 7 * 24 * time.Hour, true},
		"no time at all":             {func(r *api.ObjectRequest) { query(r, "Expires=3600", "Expires=0"); resign(r) }, 0, false},
		"negative time":              {func(r *api.ObjectRequest) { query(r, "Expires=3600", "Expires=-1"); resign(r) }, 0, false},
		"broken date":                {func(r *api.ObjectRequest) { query(r, "T1", "T9"); resign(r) }, 0, false},
		"at the end":                 {func(r *api.ObjectRequest) {}, time.Hour, true},
		"a little late":              {func(r *api.ObjectRequest) {}, time.Hour + 4*time.Minute, true},
		"too late":                   {func(r *api.ObjectRequest) {}, time.Hour + 6*time.Minute, false},
		"signer's clock a bit ahead": {func(r *api.ObjectRequest) {}, -4 * time.Minute, true},
		"signer's clock far ahead":   {func(r *api.ObjectRequest) {}, -6 * time.Minute, false},
	} {
		r := *good
		r.Header = maps.Clone(good.Header)
		tt.change(&r)
		if err := k.Verify(&r, at.Add(tt.now)); (err == nil) != tt.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := (S3Key{ID: k.ID, Secret: "guess"}).Verify(good, at); err == nil {
		t.Error("another secret works too")
	}
}

func TestMeta(t *testing.T) {
	r := &api.ObjectRequest{
		RawQuery: "X-Amz-SignedHeaders=host%3Bx-amz-meta-cachekey",
		Header:   map[string]string{"x-amz-meta-cachekey": "deps", "x-amz-meta-forged": "x", "content-type": "y"},
	}
	m, err := Meta(r)
	if err != nil || len(m) != 1 || m["cachekey"] != "deps" {
		t.Errorf("got %v, %v", m, err)
	}
	r.Header["x-amz-meta-cachekey"] = strings.Repeat("x", 3000)
	if _, err := Meta(r); err == nil {
		t.Error("metadata of any size is accepted")
	}
}

func TestObject(t *testing.T) {
	for path, want := range map[string][2]string{
		"/runherd/runner/abc/project/10/key":              {"runner/abc/project/10", "key"},
		"/runherd/some/path/runner/abc/project/10/a/b%20": {"some/path/runner/abc/project/10", "a/b "},
		"/runherd/project/10/d0/d03a":                     {"project/10", "d0/d03a"},
		// The key belongs to the job, so it cannot name another project.
		"/runherd/project/10/x/project/20/key":            {"project/10", "x/project/20/key"},
		"/runherd/runner/abc/project/10%2Fproject/20/key": {"runner/abc/project/10", "project/20/key"},

		"/other/runner/abc/project/10/key":                    {},
		"/runherd":                                            {},
		"/runherd/":                                           {},
		"/runherd/project/10":                                 {},
		"/runherd/project/10/":                                {},
		"/runherd/project/ten/key":                            {},
		"/runherd/xproject/10/key":                            {},
		"/runherd/runner/abc/key":                             {},
		"/runherd/project/10/../20/key":                       {},
		"/runherd/project/10/%2e%2e/20/key":                   {},
		"/runherd/project/10/%2E%2E%2F20/key":                 {},
		"/runherd/project/10/./key":                           {},
		"/runherd/project/10//key":                            {},
		"/runherd//project/10/key":                            {},
		"/runherd/project/10/a%00b":                           {},
		"/runherd/project/10/a%0Ab":                           {},
		"/runherd/project/10/%ff":                             {},
		"/runherd/project/10/%zz":                             {},
		"/runherd/project/10/" + strings.Repeat("x", maxName): {},
	} {
		project, key, err := Object(path)
		if (err == nil) != (want[0] != "") || project != want[0] || key != want[1] {
			t.Errorf("%s = %q, %q, %v", path, project, key, err)
		}
	}
}
