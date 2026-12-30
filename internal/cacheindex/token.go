// Package cacheindex holds the rules of the cache: which proof a request needs,
// and what the asker may then read and write. It neither stores nor moves
// anything.
package cacheindex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Token is what GitHub vouches for about a job in its ACTIONS_RUNTIME_TOKEN.
type Token struct {
	RepositoryID string
	grants       []grant
}

// grant opens the cache of one ref.
type grant struct {
	Scope      string
	Permission int // bits
}

const (
	mayRead  = 1
	mayWrite = 2
)

// Readable returns the refs whose cache the job may read: its own first, then
// the others in GitHub's order.
func (t *Token) Readable() []string {
	var own, others []string
	for _, g := range t.grants {
		switch {
		case g.Permission&mayRead == 0:
		case g.Permission&mayWrite != 0:
			own = append(own, g.Scope)
		default:
			others = append(others, g.Scope)
		}
	}
	return append(own, others...)
}

// Writable returns the one ref whose cache the job may write. It is empty when
// there is none, and also when there are several: nothing says which is meant.
func (t *Token) Writable() string {
	ref := ""
	for _, g := range t.grants {
		if g.Permission&mayWrite == 0 {
			continue
		}
		if ref != "" {
			return ""
		}
		ref = g.Scope
	}
	return ref
}

// Tokens checks runtime tokens. It is safe for concurrent use.
type Tokens struct {
	HTTP *http.Client

	mu      sync.Mutex
	issuers map[string]*issuer
}

// leeway forgives clocks that are a little off.
const leeway = time.Minute

// Verify returns what a token says, provided that the GitHub server at host has
// signed it and that it has not expired. Its errors never quote the token.
func (t *Tokens) Verify(ctx context.Context, host, token string) (*Token, error) {
	// Naming the one algorithm GitHub uses rules out "none", and HS256 with the
	// public key as its secret.
	signed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return nil, errors.New("it is not a JWT signed with RS256")
	}
	address := issuerOf(host)
	key, err := t.issuer(address).key(ctx, t.HTTP, signed.Headers[0].KeyID)
	if err != nil {
		return nil, err
	}
	var std jwt.Claims
	var own struct {
		Access       string `json:"ac"` // JSON inside JSON
		RepositoryID string `json:"repository_id"`
	}
	if err := signed.Claims(key, &std, &own); err != nil {
		return nil, errors.New("its signature is wrong, or its content is not what GitHub sends")
	}
	if !issuedBy(std.Issuer, address) {
		return nil, errors.New("another server issued it")
	}
	if std.Expiry == nil || std.ValidateWithLeeway(jwt.Expected{Time: time.Now()}, leeway) != nil {
		return nil, errors.New("it has expired or is not valid yet; if the job is still running, check this server's clock")
	}
	if _, err := strconv.ParseUint(own.RepositoryID, 10, 64); err != nil {
		return nil, errors.New("it does not name a repository")
	}
	out := &Token{RepositoryID: own.RepositoryID}
	if json.Unmarshal([]byte(own.Access), &out.grants) != nil || len(out.grants) == 0 {
		return nil, errors.New("it does not open any cache")
	}
	for _, g := range out.grants {
		if g.Scope == "" {
			return nil, errors.New("it opens a cache without a name")
		}
	}
	return out, nil
}

// issuerOf returns who signs the tokens of a GitHub server, see
// https://docs.github.com/en/enterprise-cloud@latest/actions/reference/security/oidc
// and the same page for enterprise-server.
func issuerOf(host string) string {
	switch {
	case host == "github.com":
		return "https://token.actions.githubusercontent.com"
	case strings.HasSuffix(host, ".ghe.com"):
		return "https://token.actions." + host
	default:
		return "https://" + host + "/_services/token"
	}
}

var enterprise = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// issuedBy compares the issuer in a token. Enterprises can have their name added
// to it. The keys stay the same, so this name proves nothing and is not needed.
func issuedBy(claim, address string) bool {
	name, ok := strings.CutPrefix(claim, address+"/")
	return claim == address || ok && enterprise.MatchString(name)
}
