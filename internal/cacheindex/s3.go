package cacheindex

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Aero123421/runherd/internal/api"
)

// Bucket is the only bucket there is.
const Bucket = "runherd"

const (
	algorithm  = "AWS4-HMAC-SHA256"
	maxExpires = 7 * 24 * 60 * 60 // seconds, as Amazon allows
	// clockSkew forgives a gitlab-runner whose clock is off.
	clockSkew = 5 * time.Minute

	metaPrefix = "x-amz-meta-"
	maxMeta    = 2 << 10 // names and values together, as Amazon allows
	maxName    = 1 << 10 // of an object, as Amazon allows
)

// S3Key is what gitlab-runner signs the addresses with that it gives to jobs.
type S3Key struct {
	ID     string
	Secret string
}

// Verify checks a presigned request the way Amazon documents it for query
// parameters (Signature Version 4):
// https://docs.aws.amazon.com/AmazonS3/latest/developerguide/sigv4-query-string-auth.html
//
// The signature covers the method, the host, the path, the whole query and the
// headers it names. Nothing else in the request can be believed.
func (k S3Key) Verify(r *api.ObjectRequest, now time.Time) error {
	q, err := url.ParseQuery(r.RawQuery)
	if err != nil || q.Get("X-Amz-Algorithm") != algorithm {
		return errors.New("the address is not presigned with " + algorithm)
	}
	id, scope, _ := strings.Cut(q.Get("X-Amz-Credential"), "/")
	day, _, _ := strings.Cut(q.Get("X-Amz-Date"), "T")
	if s := strings.Split(scope, "/"); id != k.ID || len(s) != 4 || s[0] != day || s[2] != "s3" || s[3] != "aws4_request" {
		return errors.New("the address is signed with another key; compare the settings of gitlab-runner with those of this server")
	}
	if !slices.Contains(signedHeaders(q), "host") {
		return errors.New("the signature does not cover the host")
	}
	got, err := hex.DecodeString(q.Get("X-Amz-Signature"))
	if err != nil || !hmac.Equal(got, k.signature(r, q)) {
		return errors.New("the signature does not match the request")
	}

	from, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	seconds, err2 := strconv.Atoi(q.Get("X-Amz-Expires"))
	switch {
	case err != nil || err2 != nil || seconds < 1 || seconds > maxExpires:
		return errors.New("the address does not say for how long it is valid, or it is for more than a week")
	case now.Before(from.Add(-clockSkew)):
		return errors.New("the address is from the future; check the clock of the machine with gitlab-runner")
	case now.After(from.Add(time.Duration(seconds)*time.Second + clockSkew)):
		return errors.New("the address has expired")
	}
	return nil
}

func signedHeaders(q url.Values) []string { return strings.Split(q.Get("X-Amz-SignedHeaders"), ";") }

// signature computes the only signature that is right for a request.
func (k S3Key) signature(r *api.ObjectRequest, q url.Values) []byte {
	headers := ""
	for _, name := range signedHeaders(q) {
		value := r.Header[name]
		if name == "host" {
			value = r.Host
		}
		headers += name + ":" + strings.Join(strings.Fields(value), " ") + "\n"
	}
	request := sha256.Sum256([]byte(strings.Join([]string{
		r.Method, r.Path, canonicalQuery(q), headers, q.Get("X-Amz-SignedHeaders"), "UNSIGNED-PAYLOAD",
	}, "\n")))
	_, scope, _ := strings.Cut(q.Get("X-Amz-Credential"), "/")
	key := []byte("AWS4" + k.Secret)
	for step := range strings.SplitSeq(scope, "/") { // day, region, service and a fixed word
		key = sign(key, step)
	}
	return sign(key, strings.Join([]string{algorithm, q.Get("X-Amz-Date"), scope, hex.EncodeToString(request[:])}, "\n"))
}

func sign(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(text))
	return h.Sum(nil)
}

// canonicalQuery writes the query in the one form that signatures are made of:
// sorted, and with everything encoded that is not a letter, digit, or one of
// "-._~".
func canonicalQuery(q url.Values) string {
	encode := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	var pairs [][2]string
	for name, values := range q {
		if name == "X-Amz-Signature" {
			continue
		}
		for _, v := range values {
			pairs = append(pairs, [2]string{encode(name), encode(v)})
		}
	}
	slices.SortFunc(pairs, func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p[0] + "=" + p[1]
	}
	return strings.Join(out, "&")
}

// Meta returns the metadata of an upload, by names without "x-amz-meta-". Only
// signed headers count: the others may come from the job.
func Meta(r *api.ObjectRequest) (map[string]string, error) {
	q, err := url.ParseQuery(r.RawQuery)
	if err != nil {
		return nil, err
	}
	out, size := map[string]string{}, 0
	for _, header := range signedHeaders(q) {
		if name, ok := strings.CutPrefix(header, metaPrefix); ok {
			out[name] = r.Header[header]
			size += len(name) + len(out[name])
		}
	}
	if size > maxMeta {
		return nil, errors.New("the metadata is larger than 2 KiB")
	}
	return out, nil
}

// objectName is how gitlab-runner names cached files:
// [<path>/][runner/<token>/]project/<id>/<key>. The key comes from the job's
// configuration, everything before it from the runner's. So the first project in
// the name is the one that counts.
var objectName = regexp.MustCompile(`^((?:.+?/)??project/[0-9]+)/(.+)$`)

// Object splits the path of a request into the project and the key. Both
// together always say the full name, so two names never become one.
func Object(path string) (project, key string, err error) {
	name, err := url.PathUnescape(path)
	if err != nil {
		return "", "", errors.New("the path is not valid")
	}
	name, ok := strings.CutPrefix(name, "/"+Bucket+"/")
	if !ok {
		return "", "", errors.New("there is only the bucket " + Bucket)
	}
	if len(name) > maxName || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", "", errors.New("the name of the object is too long or has characters that are not allowed")
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." {
			return "", "", errors.New("the name of the object has empty parts or dots only")
		}
	}
	m := objectName.FindStringSubmatch(name)
	if m == nil {
		return "", "", errors.New("the name of the object does not belong to a project")
	}
	return m[1], m[2], nil
}
