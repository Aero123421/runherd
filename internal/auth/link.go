package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	linkFor  = 5 * time.Minute
	maxLinks = 100
)

// links are the one-time links that were not used yet. They live in memory: a
// restart of the server ends them.
type links struct {
	mu   sync.Mutex
	open map[string]link // by the hash of the token
}

type link struct {
	by       string
	issuedAt time.Time
	until    time.Time
}

// Link makes a link that signs in whoever opens it first, as an administrator and
// in the name of by. The caller has to be one.
func (w *Web) Link(by string) (address string, until time.Time, err error) {
	w.links.mu.Lock()
	defer w.links.mu.Unlock()
	now := time.Now().UTC()
	maps.DeleteFunc(w.links.open, func(_ string, l link) bool { return now.After(l.until) })
	if len(w.links.open) >= maxLinks {
		return "", time.Time{}, errors.New("there are too many links that nobody used yet; wait a few minutes")
	}
	token := id.Secret()
	l := link{by: by, issuedAt: now, until: now.Add(linkFor)}
	w.links.open[secrets.Hash(token)] = l
	return w.URL + "/auth/link?" + url.Values{"token": {token}}.Encode(), l.until, nil
}

// find looks a link up, and uses it up when take is set.
func (l *links) find(token string, take bool) (link, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := secrets.Hash(token)
	found, ok := l.open[key]
	if take {
		delete(l.open, key)
	}
	return found, ok && time.Now().Before(found.until)
}

// stands reports whether a session from a link still counts. If an API token was
// used to make the link, that token has to be there still: whoever deletes one
// because it was stolen must not have to look for what the thief made of it.
func (w *Web) stands(ctx context.Context, s *store.Session) (bool, error) {
	name, ok := strings.CutPrefix(s.Name, "token:")
	if !ok {
		return true, nil // somebody on the server itself
	}
	tokens, err := w.DB.Tokens(ctx)
	return slices.ContainsFunc(tokens, func(t *store.Token) bool {
		// A new token may have the name of an old one.
		same := t.Name == name && t.CreatedAt.Before(s.CreatedAt) && Identity{Role: t.Role, Targets: t.Targets}.Can(api.RoleAdmin)
		return same && (t.ExpiresAt.IsZero() || time.Now().Before(t.ExpiresAt))
	}), err
}

var deadLink = text{"This link does not work any more. It is good for five minutes and for one use.",
	"このリンクはもう使えません。有効なのは 5 分間、1 回だけです。"}

// showLink asks for a click, because programs that show a preview of a link open
// it too.
func (w *Web) showLink(rw http.ResponseWriter, r *http.Request) {
	if !w.mayEnter(rw, r) {
		return
	}
	token := r.URL.Query().Get("token")
	l, ok := w.links.find(token, false)
	if !ok {
		w.show(rw, r, http.StatusNotFound, page{Text: deadLink})
		return
	}
	w.show(rw, r, http.StatusOK, page{Token: token, Text: text{"This link signs you in as " + l.by + ", with all rights of an administrator.",
		"このリンクで " + l.by + " としてサインインします。管理者のすべての権限を持ちます。"}})
}

func (w *Web) useLink(rw http.ResponseWriter, r *http.Request) {
	if !w.mayTry(rw, r) {
		return
	}
	r.Body = http.MaxBytesReader(rw, r.Body, 4096)
	l, ok := w.links.find(r.PostFormValue("token"), true)
	if !ok {
		w.refuse(rw, r, Identity{Name: "unknown"}, http.StatusForbidden, "a sign-in link that is not valid", deadLink)
		return
	}
	s := store.Session{Name: l.by, Link: true, CreatedAt: l.issuedAt}
	if ok, err := w.stands(r.Context(), &s); err != nil {
		w.fail(rw, r, err)
		return
	} else if !ok {
		w.refuse(rw, r, Identity{Name: "unknown"}, http.StatusForbidden, "a sign-in link that is not valid", deadLink)
		return
	}
	w.signIn(rw, r, s, map[string]any{"with": "link"})
}
