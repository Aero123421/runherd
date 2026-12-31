// Package github turns jobs offered by GitHub into VMs, and VMs into runners.
//
// It uses GitHub's runner scale sets: one long poll per account (or repository)
// and label, outbound only, no webhooks.
package github

import (
	"bytes"
	"cmp"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/Aero123421/runherd/internal/version"
)

// App is one GitHub App and how to sign as it.
type App struct {
	Name     string
	URL      string // https://github.com or a GHES address
	ClientID string
	Signer   scaleset.JWTProvider
}

// KeySigner signs with a private key in PEM form.
func KeySigner(clientID string, keyPEM []byte) (scaleset.JWTProvider, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("the private key is not a PEM file")
	}
	var key any
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		if key, err = x509.ParsePKCS8PrivateKey(block.Bytes); err != nil {
			return nil, errors.New("the private key is not an RSA key")
		}
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the private key is not an RSA key")
	}
	return &scaleset.SignerJWTProvider{ClientID: clientID, Signer: crypto.Signer(rsaKey)}, nil
}

// CommandSigner signs with an external command, for keys that must not leave a
// KMS or HSM. The command reads the bytes to sign and prints the RS256
// signature in base64.
func CommandSigner(clientID string, command []string) scaleset.JWTProvider {
	return scaleset.JWTProviderFunc(func(ctx context.Context) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		now := time.Now()
		claims, err := json.Marshal(map[string]any{"iss": clientID, "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix()})
		if err != nil {
			return "", err
		}
		b64 := base64.RawURLEncoding
		input := b64.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + b64.EncodeToString(claims)
		cmd := exec.CommandContext(ctx, command[0], command[1:]...)
		cmd.Stdin = strings.NewReader(input)
		cmd.WaitDelay = time.Second // or whatever it leaves running could hold us up
		out, err := cmd.Output()
		if e, ok := errors.AsType[*exec.ExitError](err); ok && len(e.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(e.Stderr))
		}
		if err != nil {
			return "", fmt.Errorf("sign_command: %w", err)
		}
		sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
		if err != nil {
			return "", errors.New("sign_command: the output is not base64")
		}
		return input + "." + b64.EncodeToString(sig), nil
	})
}

// forPolls makes a client fit for many long polls. Over HTTP/2 they share one
// connection, which may die without a word, as when a router starts anew: without
// pings the system gives it up only after a quarter of an hour. Over HTTP/1.1 each
// has its own, which stays when many end at the same time.
func forPolls(h *http.Client) *http.Client {
	own := *h
	if tr, ok := h.Transport.(*http.Transport); ok {
		tr = tr.Clone()
		tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}
		tr.MaxIdleConnsPerHost = tr.MaxIdleConns
		own.Transport = tr
	}
	return &own
}

// restTimeout bounds one REST request.
const restTimeout = 30 * time.Second

// rest calls GitHub's REST API as an App.
type rest struct {
	app  App
	base string
	http *http.Client

	mu      sync.Mutex
	tokens  map[int64]token
	flights map[int64]*tokenFlight
}

type token struct {
	value   string
	expires time.Time
}

type tokenFlight struct {
	done  chan struct{}
	token string
	err   error
}

func newREST(app App, client *http.Client) *rest {
	return &rest{
		app:     app,
		base:    APIBase(app.URL),
		http:    restClient(client),
		tokens:  map[int64]token{},
		flights: map[int64]*tokenFlight{},
	}
}

// restClient returns a shallow copy of client that refuses cross-origin
// redirects so Authorization headers and tokens never leave the API origin.
func restClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	own := *client
	prev := own.CheckRedirect
	own.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
			req.Header.Del("Authorization")
			return fmt.Errorf("refusing redirect to a different origin: %s://%s", req.URL.Scheme, req.URL.Host)
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &own
}

func sameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil &&
		strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(normalizedHost(a), normalizedHost(b))
}

func normalizedHost(u *url.URL) string {
	host, port := u.Hostname(), u.Port()
	if (strings.EqualFold(u.Scheme, "https") && port == "443") || (strings.EqualFold(u.Scheme, "http") && port == "80") {
		port = ""
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

// Address checks the address of a GitHub and brings it into the form that this
// package expects. Empty stands for github.com.
func Address(s string) (string, error) {
	address := strings.ToLower(strings.TrimRight(cmp.Or(s, "https://github.com"), "/"))
	if u, err := url.Parse(address); err != nil || u.Host == "" || address != "https://"+u.Host {
		return "", fmt.Errorf("%q must be https://github.com or the address of your GitHub Enterprise Server", s)
	}
	return address, nil
}

// APIBase returns the REST address that belongs to a GitHub address.
func APIBase(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return address
	}
	switch host := strings.ToLower(u.Host); {
	case host == "github.com" || host == "www.github.com":
		return "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		return "https://api." + host
	}
	return strings.TrimRight(address, "/") + "/api/v3"
}

// Error is an answer of the REST API that is not a success.
type Error struct {
	Status     int
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string { return fmt.Sprintf("GitHub answered %d: %s", e.Status, e.Message) }

func (r *rest) do(ctx context.Context, method, path, bearer string, out any) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, restTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, r.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", version.UserAgent)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		var e struct{ Message string }
		if json.Unmarshal(body, &e) != nil || e.Message == "" {
			e.Message = resp.Status
		}
		return resp.Header, &Error{Status: resp.StatusCode, Message: e.Message, RetryAfter: retryAfter(resp, e.Message)}
	}
	if out == nil {
		return resp.Header, nil
	}
	return resp.Header, json.Unmarshal(body, out)
}

// retryAfter tells whether an answer means that we ask too often, and how long to
// wait: https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api
func retryAfter(resp *http.Response, message string) time.Duration {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0
	}
	var n int64
	if _, err := fmt.Sscan(resp.Header.Get("Retry-After"), &n); err == nil {
		return time.Duration(max(min(n, 3600), 1)) * time.Second
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if _, err := fmt.Sscan(resp.Header.Get("X-RateLimit-Reset"), &n); err == nil {
			return max(time.Until(time.Unix(n, 0)), time.Second)
		}
	}
	if resp.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(message), "rate limit") {
		return time.Minute
	}
	return 0
}

// installationToken returns a token that may act in one installation, coalescing
// concurrent refreshes per installation so parallel repository checks do not
// stampede GitHub.
func (r *rest) installationToken(ctx context.Context, installation int64) (string, error) {
	for {
		r.mu.Lock()
		if t := r.tokens[installation]; time.Until(t.expires) > 5*time.Minute {
			r.mu.Unlock()
			return t.value, nil
		}
		if f := r.flights[installation]; f != nil {
			r.mu.Unlock()
			select {
			case <-f.done:
				if f.err != nil && errors.Is(f.err, context.Canceled) && ctx.Err() == nil {
					continue
				}
				return f.token, f.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		f := &tokenFlight{done: make(chan struct{})}
		if r.flights == nil {
			r.flights = map[int64]*tokenFlight{}
		}
		r.flights[installation] = f
		r.mu.Unlock()

		tok, exp, err := r.fetchInstallationToken(ctx, installation)

		r.mu.Lock()
		if err == nil {
			r.tokens[installation] = token{tok, exp}
		}
		f.token, f.err = tok, err
		delete(r.flights, installation)
		close(f.done)
		r.mu.Unlock()
		return tok, err
	}
}

func (r *rest) fetchInstallationToken(ctx context.Context, installation int64) (string, time.Time, error) {
	jwt, err := r.app.Signer.Token(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if _, err := r.do(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", installation), jwt, &out); err != nil {
		return "", time.Time{}, err
	}
	return out.Token, out.ExpiresAt, nil
}

// invalidateToken removes the cached token for installation only if it still
// equals used, so a delayed 401 never discards a newer refreshed token.
func (r *rest) invalidateToken(installation int64, used string) {
	if used == "" {
		return
	}
	r.mu.Lock()
	if r.tokens[installation].value == used {
		delete(r.tokens, installation)
	}
	r.mu.Unlock()
}

type installation struct {
	ID      int64 `json:"id"`
	Account struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Slug  string `json:"slug"` // enterprises have no login
	} `json:"account"`
	TargetType  string     `json:"target_type"` // Organization, User, Enterprise
	SuspendedAt *time.Time `json:"suspended_at"`
}

func (r *rest) installations(ctx context.Context) ([]installation, error) {
	return pages(ctx, r, "/app/installations?per_page=100", r.app.Signer.Token, func(p []installation) []installation { return p })
}

type repository struct {
	ID       int64     `json:"id"`
	FullName string    `json:"full_name"`
	Archived bool      `json:"archived"`
	Disabled bool      `json:"disabled"`
	PushedAt time.Time `json:"pushed_at"`
}

type repositoryPage struct {
	Repositories []repository `json:"repositories"`
}

func (r *rest) repositories(ctx context.Context, installation int64) ([]repository, error) {
	var usedMu sync.Mutex
	var lastUsed string
	bearer := func(ctx context.Context) (string, error) {
		t, err := r.installationToken(ctx, installation)
		if err == nil {
			usedMu.Lock()
			lastUsed = t
			usedMu.Unlock()
		}
		return t, err
	}
	all, err := pages(ctx, r, "/installation/repositories?per_page=100", bearer, func(p repositoryPage) []repository { return p.Repositories })
	if e, ok := errors.AsType[*Error](err); ok && e.Status == http.StatusUnauthorized {
		// The token was withdrawn before its time, as after a suspension.
		usedMu.Lock()
		used := lastUsed
		usedMu.Unlock()
		r.invalidateToken(installation, used)
	}
	return all, err
}

// workflows counts a repository's workflows. The App needs actions: read.
func (r *rest) workflows(ctx context.Context, installation int64, repo string) (int, error) {
	t, err := r.installationToken(ctx, installation)
	if err != nil {
		return 0, err
	}
	var out struct {
		TotalCount int `json:"total_count"`
	}
	_, err = r.do(ctx, http.MethodGet, "/repos/"+repo+"/actions/workflows?per_page=1", t, &out)
	if e, ok := errors.AsType[*Error](err); ok && e.Status == http.StatusUnauthorized {
		r.invalidateToken(installation, t)
	}
	return out.TotalCount, err
}

// pages collects all pages of a list. It never follows a link to another host,
// because the token goes along.
func pages[P, T any](ctx context.Context, r *rest, path string, bearer func(context.Context) (string, error), items func(P) []T) ([]T, error) {
	const most = 1000
	var all []T
	for n := 0; path != ""; n++ {
		if n == most {
			return nil, errors.New("GitHub's list does not end")
		}
		t, err := bearer(ctx)
		if err != nil {
			return nil, err
		}
		var page P
		header, err := r.do(ctx, http.MethodGet, path, t, &page)
		if err != nil {
			return nil, err
		}
		all = append(all, items(page)...)
		if path, err = nextPages(header.Values("Link"), r.base); err != nil {
			return nil, err
		}
	}
	return all, nil
}

func nextPages(links []string, base string) (string, error) {
	for _, link := range links {
		path, err := nextPage(link, base)
		if err != nil {
			return "", err
		}
		if path != "" {
			return path, nil
		}
	}
	return "", nil
}

func nextPage(link, base string) (string, error) {
	for part := range strings.SplitSeq(link, ",") {
		target, params, _ := strings.Cut(part, ";")
		if !isRelNext(params) {
			continue
		}
		target = strings.Trim(strings.TrimSpace(target), "<>")
		path, ok := strings.CutPrefix(target, base+"/")
		if !ok {
			return "", fmt.Errorf("the next page is on another host: %s", target)
		}
		return "/" + path, nil
	}
	return "", nil
}

func isRelNext(params string) bool {
	for param := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		for rel := range strings.FieldsSeq(v) {
			if strings.EqualFold(rel, "next") {
				return true
			}
		}
	}
	return false
}
