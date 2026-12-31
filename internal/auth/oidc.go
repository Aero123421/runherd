package auth

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// flowFor is how long somebody may take at the identity provider.
	flowFor = 10 * time.Minute
	// providerFor is how long to rely on what the provider says about itself.
	providerFor = time.Hour
	callTimeout = 15 * time.Second
	maxAnswer   = 1 << 20
	maxGroups   = 1000
)

// provider is the company's sign-in service. It may be unreachable when the
// server starts, so it is only asked when somebody signs in.
type provider struct {
	mu     sync.Mutex
	at     time.Time // of the last attempt to ask it about itself
	failed error     // what came of that
	remote *oidc.Provider
}

// client bounds what the provider can make us wait for and read.
func (w *Web) client() *http.Client {
	return &http.Client{Transport: bounded{w.HTTP.Transport}, Timeout: callTimeout}
}

type bounded struct{ next http.RoundTripper }

func (b bounded) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := cmp.Or(b.next, http.DefaultTransport).RoundTrip(r)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, maxAnswer), resp.Body}
	}
	return resp, err
}

// discover returns what the provider says about itself.
func (w *Web) discover(ctx context.Context) (*oidc.Provider, error) {
	p := &w.idp
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.remote != nil && time.Since(p.at) < providerFor {
		return p.remote, nil
	}
	if p.failed != nil && time.Since(p.at) < time.Second {
		return nil, p.failed // for everybody who has waited for the same attempt
	}
	remote, err := oidc.NewProvider(ctx, w.Auth.OIDC.Issuer)
	p.at, p.failed = time.Now(), err
	if err == nil {
		p.remote = remote
	} else if p.remote != nil {
		w.Log.Warn("could not ask the identity provider about itself, going on with what it said before", "issuer", w.Auth.OIDC.Issuer, "error", err)
		err = nil
	}
	return p.remote, err
}

// oauth says how to talk to the provider. It reads the secret each time, so that
// replacing it needs no restart.
func (w *Web) oauth(ctx context.Context) (*oidc.Provider, *oauth2.Config, error) {
	o := w.Auth.OIDC
	remote, err := w.discover(ctx)
	if err != nil {
		return nil, nil, err
	}
	c := &oauth2.Config{ClientID: o.ClientID, Endpoint: remote.Endpoint(), RedirectURL: w.URL + "/auth/callback", Scopes: o.Scopes}
	if o.ClientSecretFile != "" {
		b, err := os.ReadFile(o.ClientSecretFile)
		if err != nil {
			return nil, nil, err
		}
		c.ClientSecret = strings.TrimSpace(string(b))
	}
	// Left to itself, the library would try out how to send the secret, and some
	// providers do not accept a code a second time.
	var says struct {
		Methods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := remote.Claims(&says); err != nil {
		return nil, nil, err
	}
	c.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
	if c.ClientSecret == "" || len(says.Methods) > 0 && !slices.Contains(says.Methods, "client_secret_basic") {
		c.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	return remote, c, nil
}

// flow is what a browser keeps while its user is at the identity provider. It is
// sealed, and only this browser has it, so nobody can finish a sign-in that
// somebody else has started.
type flow struct {
	State    string    `json:"state"`
	Nonce    string    `json:"nonce"`
	Verifier string    `json:"verifier"`
	Until    time.Time `json:"until"`
}

const flowCookie = "runherd-signin"

func (w *Web) start(rw http.ResponseWriter, r *http.Request) {
	if w.Auth.OIDC == nil {
		w.show(rw, r, http.StatusNotFound, page{Text: text{"There is no identity provider. An administrator can set one as auth.oidc in the server's configuration.",
			"ID プロバイダーが設定されていません。管理者がサーバーの設定の auth.oidc で指定できます。"}})
		return
	}
	if r.Host != w.url.Host && !r.URL.Query().Has("here") {
		// The provider sends the browser back to ui.url, and the cookie has to be
		// there too.
		http.Redirect(rw, r, w.URL+"/auth/start?here", http.StatusSeeOther)
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), w.client()), callTimeout)
	defer cancel()
	_, oauth, err := w.oauth(ctx)
	if err != nil {
		w.Log.Error("could not start a sign-in", "issuer", w.Auth.OIDC.Issuer, "error", err)
		w.show(rw, r, http.StatusBadGateway, page{Text: text{w.issuer() + " cannot be asked right now. The server's log says why.",
			w.issuer() + " に接続できません。理由はサーバーのログにあります。"}})
		return
	}
	f := flow{State: id.Secret(), Nonce: id.Secret(), Verifier: oauth2.GenerateVerifier(), Until: time.Now().Add(flowFor)}
	plain, err := json.Marshal(f)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	sealed, err := w.Box.Seal(flowCookie, plain)
	if err != nil {
		w.fail(rw, r, err)
		return
	}
	// The way back is a link from another site, which "strict" cookies do not
	// survive.
	http.SetCookie(rw, w.cookie(flowCookie, base64.RawURLEncoding.EncodeToString(sealed), http.SameSiteLaxMode, flowFor))
	http.Redirect(rw, r, oauth.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), http.StatusSeeOther)
}

// flow reads the cookie that start has set.
func (w *Web) flow(r *http.Request) (f flow, ok bool) {
	c, err := r.Cookie(w.cookieName(flowCookie))
	if err != nil {
		return f, false
	}
	sealed, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return f, false
	}
	plain, err := w.Box.Open(flowCookie, sealed)
	if err != nil || json.Unmarshal(plain, &f) != nil {
		return f, false
	}
	return f, time.Now().Before(f.Until)
}

func (w *Web) callback(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f, ok := w.flow(r)
	http.SetCookie(rw, w.cookie(flowCookie, "", http.SameSiteLaxMode, -time.Second))
	if !ok || w.Auth.OIDC == nil || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
		// Anybody can open this address, so it says nothing about anybody.
		w.show(rw, r, http.StatusBadRequest, page{Text: text{"This sign-in was started in another window or too long ago.",
			"このサインインは別のウィンドウで始まったか、時間がたちすぎています。"}})
		return
	}
	if !w.mayTry(rw, r) {
		return
	}
	if q.Has("error") {
		why := printable(strings.TrimSpace(q.Get("error")+" "+q.Get("error_description")), 300)
		w.refuse(rw, r, Identity{Name: "unknown"}, http.StatusForbidden, why, text{w.issuer() + " did not let you in: " + why, w.issuer() + " がサインインを許可しませんでした: " + why})
		return
	}
	ctx, cancel := context.WithTimeout(oidc.ClientContext(r.Context(), w.client()), callTimeout)
	defer cancel()
	who, err := w.exchange(ctx, f, q.Get("code"))
	if err != nil {
		w.Log.Error("could not finish a sign-in", "issuer", w.Auth.OIDC.Issuer, "error", printable(err.Error(), 1000))
		w.refuse(rw, r, Identity{Name: "unknown"}, http.StatusForbidden, "not confirmed by "+w.issuer(), text{
			w.issuer() + " did not confirm who you are. The server's log says more.", w.issuer() + " で本人確認ができませんでした。詳細はサーバーのログにあります。"})
		return
	}
	s := store.Session{Name: who.name(), Email: who.email, Groups: who.groups}
	role, targets, ok := assign(w.Auth.Roles, s.Email, s.Groups)
	if !ok {
		say := text{"You are " + s.Name + " at " + w.issuer() + ", but nobody has given you a role here. Ask an administrator to add you to auth.roles.",
			w.issuer() + " では " + s.Name + " ですが、ここでのロールがありません。管理者に auth.roles への追加を依頼してください。"}
		if who.unverified {
			say.en += " Your e-mail address does not count, because " + w.issuer() + " does not say that it is verified. Your groups do."
			say.ja += w.issuer() + " がメールアドレスを確認済みとしていないため、アドレスではなくグループだけで判定します。"
		}
		w.refuse(rw, r, Identity{Name: s.Name}, http.StatusForbidden, "no role", say)
		return
	}
	detail := map[string]any{"with": w.issuer(), "subject": who.subject, "role": role}
	if len(targets) > 0 {
		detail["targets"] = targets
	}
	w.signIn(rw, r, s, detail)
}

// person is what the identity provider says about somebody.
type person struct {
	subject    string // the only thing that never changes
	email      string // empty unless verified
	unverified bool   // there is an address, but nobody vouches for it
	nickname   string // chosen by the person
	groups     []string
}

// name is what the audit log calls a person. Something they chose themselves is
// not enough.
func (p person) name() string {
	if p.email != "" {
		return p.email
	}
	return printable(cmp.Or(p.nickname, "somebody"), 100) + " (" + printable(p.subject, 255) + ")"
}

// exchange turns the code of a finished sign-in into a person.
func (w *Web) exchange(ctx context.Context, f flow, code string) (p person, err error) {
	remote, oauth, err := w.oauth(ctx)
	if err != nil {
		return p, err
	}
	tokens, err := oauth.Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return p, fmt.Errorf("exchange the code: %w", err)
	}
	raw, ok := tokens.Extra("id_token").(string)
	if !ok {
		return p, errors.New("the answer has no id_token; does the client have the scope openid?")
	}
	t, err := remote.Verifier(&oidc.Config{ClientID: oauth.ClientID}).Verify(ctx, raw)
	if err != nil {
		return p, err
	}
	if subtle.ConstantTimeCompare([]byte(t.Nonce), []byte(f.Nonce)) != 1 {
		return p, errors.New("the id_token belongs to another sign-in")
	}
	if t.Subject == "" {
		return p, errors.New("the id_token does not say whom it is about")
	}
	if p, err = w.person(t.Subject, t.Claims); err != nil {
		return p, err
	}
	if p.groups == nil || p.email == "" && !p.unverified {
		// Some providers only put the least into the token.
		info, err := remote.UserInfo(ctx, oauth2.StaticTokenSource(tokens))
		if err != nil || info.Subject != t.Subject {
			w.Log.Info("the identity provider says nothing more about a person", "subject", printable(t.Subject, 255), "error", err)
			return p, nil
		}
		more, err := w.person(info.Subject, info.Claims)
		if err != nil {
			return p, err
		}
		if p.email == "" && !p.unverified {
			p.email, p.unverified = more.email, more.unverified
		}
		if p.groups == nil {
			p.groups = more.groups
		}
		p.nickname = cmp.Or(p.nickname, more.nickname)
	}
	return p, nil
}

// person reads one set of claims.
func (w *Web) person(subject string, claims func(any) error) (p person, err error) {
	var all map[string]json.RawMessage
	if err := claims(&all); err != nil {
		return p, err
	}
	p = person{subject: subject, groups: claimed(all[w.Auth.OIDC.GroupsClaim])}
	if len(p.groups) > maxGroups {
		w.Log.Warn("a person is in too many groups, only the first ones count", "subject", printable(subject, 255), "groups", len(p.groups))
		p.groups = p.groups[:maxGroups]
	}
	if email := first(claimed(all["email"])); email != "" {
		// Without this, somebody could just call themselves boss@example.com.
		if v := string(all["email_verified"]); v == "true" || v == `"true"` {
			p.email = printable(email, 254)
		} else {
			p.unverified = true
		}
	}
	p.nickname = cmp.Or(first(claimed(all["preferred_username"])), first(claimed(all["name"])))
	return p, nil
}

// claimed reads a claim with one text or a list of them.
func claimed(raw json.RawMessage) []string {
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		return many
	}
	var one string
	if json.Unmarshal(raw, &one) == nil && one != "" {
		return []string{one}
	}
	return nil
}

func first(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// printable cuts text from elsewhere down to something that a log can hold, and
// that reads the way it is written.
func printable(s string, most int) string {
	r := []rune(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?")))
	return string(r[:min(len(r), most)])
}

// issuer names the provider for people.
func (w *Web) issuer() string {
	if w.Auth.OIDC == nil {
		return ""
	}
	if u, err := url.Parse(w.Auth.OIDC.Issuer); err == nil && u.Host != "" {
		return u.Host
	}
	return w.Auth.OIDC.Issuer
}
