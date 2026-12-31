package cacheindex

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const (
	// fetchEvery limits how often keys are fetched, whatever the reason: anyone
	// can invent key IDs.
	fetchEvery = 30 * time.Second
	// keysFresh is when keys are fetched again, so that one that GitHub gives up
	// stops working here too. While that fails they are good for keysUsable.
	keysFresh  = time.Hour
	keysUsable = 24 * time.Hour
	// requestTimeout holds for each of the two requests. A job waits meanwhile.
	requestTimeout = 2 * time.Second
	maxAnswer      = 1 << 20
)

// ErrKeys means that nobody can tell right now whether a token is good.
var ErrKeys = errors.New("GitHub's public keys cannot be fetched")

// issuer is someone who signs tokens.
type issuer struct {
	address string
	keys    atomic.Pointer[keySet]

	mu    sync.Mutex // held while fetching
	tried time.Time
	err   error // of the last fetch
}

type keySet struct {
	byID map[string]*rsa.PublicKey
	at   time.Time
}

func (t *Tokens) issuer(address string) *issuer {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.issuers == nil {
		t.issuers = map[string]*issuer{}
	}
	if t.issuers[address] == nil {
		t.issuers[address] = &issuer{address: address}
	}
	return t.issuers[address]
}

// known returns a key from a set that is not older than age.
func (i *issuer) known(id string, age time.Duration) *rsa.PublicKey {
	set := i.keys.Load()
	if set == nil || time.Since(set.at) > age {
		return nil
	}
	return set.byID[id]
}

// key returns the key with the ID, fetching the keys when that may help.
func (i *issuer) key(ctx context.Context, client *http.Client, id string) (*rsa.PublicKey, error) {
	if k := i.known(id, keysFresh); k != nil {
		return k, nil
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if k := i.known(id, keysFresh); k != nil {
		return k, nil // somebody else has just fetched it
	}
	if time.Since(i.tried) >= fetchEvery {
		// The next attempt has to wait, so a caller that leaves must not end this
		// one for everybody.
		byID, err := fetchKeys(context.WithoutCancel(ctx), client, i.address)
		i.tried, i.err = time.Now(), err
		if err == nil {
			i.keys.Store(&keySet{byID, i.tried})
		}
	}
	if k := i.known(id, keysUsable); k != nil {
		return k, nil
	}
	if i.err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeys, i.err)
	}
	return nil, errors.New("it is signed with a key that GitHub does not list")
}

// fetchKeys gets the RSA keys of an issuer. Its OpenID configuration says where
// they are; when that cannot be read, they are looked for at the usual place.
func fetchKeys(ctx context.Context, client *http.Client, address string) (map[string]*rsa.PublicKey, error) {
	var config struct {
		Keys string `json:"jwks_uri"`
	}
	if err := getJSON(ctx, client, address+"/.well-known/openid-configuration", &config); err != nil || !validJWKSURL(config.Keys, address) {
		config.Keys = address + "/.well-known/jwks"
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := getJSON(ctx, client, config.Keys, &set); err != nil {
		return nil, err
	}
	out := map[string]*rsa.PublicKey{}
	for _, raw := range set.Keys {
		var k jose.JSONWebKey
		if k.UnmarshalJSON(raw) != nil || k.Use == "enc" {
			continue // of a kind that is of no use here
		}
		if key, ok := k.Key.(*rsa.PublicKey); ok {
			out[k.KeyID] = key
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s lists no RSA key", config.Keys)
	}
	return out, nil
}

func validJWKSURL(raw, issuer string) bool {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return false
	}
	base, err := url.Parse(issuer)
	if err != nil || !strings.EqualFold(base.Scheme, "https") || base.Host == "" || base.User != nil {
		return false
	}
	return sameOrigin(base, u)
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

func allSameOrigin(via []*http.Request, dest *url.URL) bool {
	for _, prev := range via {
		if !sameOrigin(prev.URL, dest) {
			return false
		}
	}
	return true
}

func getJSON(ctx context.Context, client *http.Client, rawURL string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	if !strings.EqualFold(req.URL.Scheme, "https") || req.URL.Host == "" || req.URL.User != nil {
		return fmt.Errorf("refusing non-https key endpoint: %s", rawURL)
	}
	if client == nil {
		client = http.DefaultClient
	}
	hc := *client
	prev := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !strings.EqualFold(req.URL.Scheme, "https") || req.URL.Host == "" || req.URL.User != nil || !allSameOrigin(via, req.URL) {
			req.Header.Del("Authorization")
			req.Header.Del("Proxy-Authorization")
			req.Header.Del("Cookie")
			return fmt.Errorf("refusing redirect to %s://%s", req.URL.Scheme, req.URL.Host)
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answers %s", rawURL, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(v); err != nil {
		return fmt.Errorf("%s: %w", rawURL, err)
	}
	return nil
}
