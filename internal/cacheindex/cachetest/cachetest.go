// Package cachetest makes the proofs that the cache asks for: tokens like those
// of GitHub and addresses like those of gitlab-runner.
package cachetest

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/Aero123421/runherd/internal/api"
)

// GitHub is a server that signs tokens and lists its keys like GitHub Enterprise
// Server.
type GitHub struct {
	*httptest.Server
	Host string
	Key  *rsa.PrivateKey // its ID is "one"

	// Answer replaces the answer to requests for the OpenID configuration.
	Answer atomic.Pointer[http.HandlerFunc]
	// Fetched counts requests for the keys.
	Fetched atomic.Int32
	keys    atomic.Pointer[[]byte]
}

// NewGitHub starts a server that ends with the test.
func NewGitHub(t testing.TB) *GitHub {
	t.Helper()
	g := &GitHub{Key: NewKey(t)}
	g.SetKeys(t, jose.JSONWebKey{Key: &g.Key.PublicKey, KeyID: "one", Algorithm: "RS256", Use: "sig"})
	keys := func(w http.ResponseWriter, r *http.Request) {
		g.Fetched.Add(1)
		_, _ = w.Write(*g.keys.Load())
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/_services/token/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		if other := g.Answer.Load(); other != nil {
			(*other)(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": g.Issuer(), "jwks_uri": g.URL + "/keys"})
	})
	mux.HandleFunc("/keys", keys)
	mux.HandleFunc("/_services/token/.well-known/jwks", keys)
	g.Server = httptest.NewTLSServer(mux)
	t.Cleanup(g.Close)
	g.Host = strings.TrimPrefix(g.URL, "https://")
	return g
}

// NewKey makes a key that no server knows.
func NewKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// Issuer is the name in the server's tokens.
func (g *GitHub) Issuer() string { return g.URL + "/_services/token" }

// SetKeys replaces the list of keys.
func (g *GitHub) SetKeys(t testing.TB, keys ...any) {
	t.Helper()
	b := encode(t, map[string]any{"keys": keys})
	g.keys.Store(&b)
}

// Claims are those of a push to main in the repository 1001. Others can be added,
// changed, or removed with nil.
func (g *GitHub) Claims(change map[string]any) map[string]any {
	c := map[string]any{
		"iss": g.Issuer(), "exp": time.Now().Add(time.Hour).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(),
		"repository_id": "1001", "ac": Access("refs/heads/main", 3),
	}
	maps.Copy(c, change)
	maps.DeleteFunc(c, func(_ string, v any) bool { return v == nil })
	return c
}

// Access is the claim that lists refs with what a job may do to their caches: 1
// is read, 2 is write.
func Access(ref string, permission int, more ...any) string {
	out := `[{"Scope":` + strconv.Quote(ref) + `,"Permission":` + strconv.Itoa(permission) + `}`
	for i := 0; i < len(more); i += 2 {
		out += `,{"Scope":` + strconv.Quote(more[i].(string)) + `,"Permission":` + strconv.Itoa(more[i+1].(int)) + `}`
	}
	return out + "]"
}

// Token signs Claims.
func (g *GitHub) Token(t testing.TB, change map[string]any) string {
	t.Helper()
	return Sign(t, jose.RS256, jose.JSONWebKey{Key: g.Key, KeyID: "one"}, g.Claims(change), nil)
}

// Sign makes a token with any key.
func Sign(t testing.TB, alg jose.SignatureAlgorithm, key any, claims map[string]any, opts *jose.SignerOptions) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, opts)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := s.Sign(encode(t, claims))
	if err != nil {
		t.Fatal(err)
	}
	out, err := sig.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Forge puts a token together without asking a library whether that makes sense.
func Forge(t testing.TB, header, claims map[string]any, sign func(text string) []byte) string {
	t.Helper()
	text := base64.RawURLEncoding.EncodeToString(encode(t, header)) + "." + base64.RawURLEncoding.EncodeToString(encode(t, claims))
	return text + "." + base64.RawURLEncoding.EncodeToString(sign(text))
}

// HS256 signs with a shared secret.
func HS256(secret []byte) func(text string) []byte {
	return func(text string) []byte { return sum(secret, text) }
}

func encode(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func sum(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(text))
	return h.Sum(nil)
}

// Presign signs a request for an hour like gitlab-runner. path is escaped, and
// the names of the headers are in lower case.
func Presign(id, secret, method, host, path string, header map[string]string) *api.ObjectRequest {
	at := time.Now().UTC()
	scope := []string{at.Format("20060102"), "us-east-1", "s3", "aws4_request"}
	names := append(slices.Collect(maps.Keys(header)), "host")
	slices.Sort(names)
	headers := ""
	for _, n := range names {
		v := header[n]
		if n == "host" {
			v = host
		}
		headers += n + ":" + v + "\n"
	}
	q := url.Values{
		"X-Amz-Algorithm": {"AWS4-HMAC-SHA256"}, "X-Amz-Credential": {id + "/" + strings.Join(scope, "/")},
		"X-Amz-Date": {at.Format("20060102T150405Z")}, "X-Amz-Expires": {"3600"}, "X-Amz-SignedHeaders": {strings.Join(names, ";")},
	}.Encode()
	request := sha256.Sum256([]byte(strings.Join([]string{method, path, q, headers, strings.Join(names, ";"), "UNSIGNED-PAYLOAD"}, "\n")))
	key := []byte("AWS4" + secret)
	for _, s := range scope {
		key = sum(key, s)
	}
	text := strings.Join([]string{"AWS4-HMAC-SHA256", at.Format("20060102T150405Z"), strings.Join(scope, "/"), hex.EncodeToString(request[:])}, "\n")
	r := &api.ObjectRequest{Method: method, Host: host, Path: path, RawQuery: q + "&X-Amz-Signature=" + hex.EncodeToString(sum(key, text)), Header: map[string]string{}}
	maps.Copy(r.Header, header)
	return r
}
