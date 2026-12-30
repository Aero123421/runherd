package github

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"runherd/internal/api"
	"runherd/internal/id"
)

// ConnectOptions say which GitHub App to make.
type ConnectOptions struct {
	URL          string                 // of GitHub, https://github.com if empty
	Organization string                 // empty for the person's own account
	Name         string                 // of the App; empty lets Connect suggest one
	Open         func(url string) error // starts a browser and returns at once; may fail
	HTTP         *http.Client
	Out          io.Writer // what the person should know
}

// connectFor is how long Connect waits for the person. GitHub's code is good for
// an hour as well.
const connectFor = time.Hour

// The form needs no click where scripts run.
var connectPage = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<title>Runherd: connect GitHub</title>
{{if .Problem}}<p>GitHub did not hand over the key of the App: {{.Problem}}
<p>Reload this page to try again, or <a href="{{.Start}}">start over</a>.
{{else}}<p>GitHub asks you next to create an App for Runherd.
<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button>Go on to GitHub</button>
</form>
<script>document.forms[0].submit()</script>
{{end}}`))

// Connect makes a GitHub App and returns its credentials. A page on this computer
// sends the browser to GitHub with everything filled in; when the person agrees
// there, GitHub sends it back with a code that stands for the App's key. After
// that the browser goes on to where the App gets installed.
//
// https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest
func Connect(ctx context.Context, o ConnectOptions) (api.ConnectGitHubRequest, error) {
	none := api.ConnectGitHubRequest{}
	github, err := Address(o.URL)
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(ctx, connectFor)
	defer cancel()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return none, err
	}
	// Nobody else on this computer, and no other page in the browser, may start
	// this or hand us an App of theirs: both would need the secret.
	secret := id.Secret()
	address := "http://" + l.Addr().String()
	start := address + "/" + secret
	manifest, action := newApp(github, o.Organization, o.Name, address+"/created")
	calls := newREST(App{URL: github}, o.HTTP)

	mux := http.NewServeMux()
	show := func(w http.ResponseWriter, status int, data map[string]string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = connectPage.Execute(w, data)
	}
	mux.HandleFunc("GET /"+secret, func(w http.ResponseWriter, r *http.Request) {
		show(w, http.StatusOK, map[string]string{"Action": action + "?state=" + secret, "Manifest": manifest})
	})
	created := make(chan newlyMade, 1)
	mux.HandleFunc("GET /created", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.FormValue("state")), []byte(secret)) != 1 {
			http.Error(w, "This link belongs to an earlier attempt.", http.StatusForbidden)
			return
		}
		var app newlyMade
		_, err := calls.do(r.Context(), http.MethodPost, "/app-manifests/"+url.PathEscape(r.FormValue("code"))+"/conversions", "", &app)
		if err == nil && (app.ClientID == "" || app.PEM == "") {
			err = errors.New("its answer has no key")
		}
		if err != nil {
			fmt.Fprintf(o.Out, "GitHub did not hand over the key of the App: %v\n", err)
			show(w, http.StatusBadGateway, map[string]string{"Problem": err.Error(), "Start": start})
			return
		}
		http.Redirect(w, r, app.HTMLURL+"/installations/new", http.StatusSeeOther)
		select {
		case created <- app:
		default: // the page was reloaded
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	defer func() { // let the browser have its answer
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if srv.Shutdown(stop) != nil {
			_ = srv.Close()
		}
		<-served
	}()

	_, port, _ := net.SplitHostPort(l.Addr().String())
	fmt.Fprintf(o.Out, "Open this page to create the GitHub App:\n\n  %s\n\n"+
		"If your browser is on another computer, run this there first: ssh -N -L %s:127.0.0.1:%s THIS-COMPUTER\n\n", start, port, port)
	if o.Open != nil {
		_ = o.Open(start) // the address is on the screen
	}
	select {
	case app := <-created:
		fmt.Fprintf(o.Out, "GitHub has created the App %s. Now choose where to install it:\n\n  %s/installations/new\n\n", app.Slug, app.HTMLURL)
		return api.ConnectGitHubRequest{
			Name: cmp.Or(o.Name, app.Slug), URL: github, ClientID: app.ClientID, AppID: app.ID, Slug: app.Slug, PrivateKey: api.Secret(app.PEM),
		}, nil
	case err := <-served:
		served <- err
		return none, err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return none, errors.New("nobody created the App at GitHub in time, run this again when you are ready")
		}
		return none, ctx.Err()
	}
}

// newlyMade is GitHub's answer to the code. It has more secrets, for webhooks and
// for signing people in, which are of no use here.
type newlyMade struct {
	ID       int64  `json:"id"`
	Slug     string `json:"slug"`
	ClientID string `json:"client_id"`
	PEM      string `json:"pem"`
	HTMLURL  string `json:"html_url"`
}

// newApp describes the App to GitHub, and says where to submit that.
//
// It asks for no more than what is used. Runners of an organization need one
// permission that has nothing to do with its code. A personal account has no
// runners of its own, only its repositories do, and GitHub lets an App manage
// those only as an administrator of the repository; reading Actions tells which
// repositories have workflows at all. Every App may read metadata.
func newApp(github, organization, name, redirect string) (manifest, action string) {
	permissions := map[string]string{"metadata": "read"}
	action, home := github+"/settings/apps/new", github
	if organization == "" {
		permissions["administration"], permissions["actions"] = "write", "read"
	} else {
		permissions["organization_self_hosted_runners"] = "write"
		home += "/" + url.PathEscape(organization)
		action = github + "/organizations/" + url.PathEscape(organization) + "/settings/apps/new"
	}
	if name == "" {
		// Names are unique at GitHub, 34 characters at most, and can still be
		// changed on its page.
		name = "runherd-" + cmp.Or(organization, strings.TrimPrefix(id.New(""), "-")[:6])
		name = strings.TrimRight(name[:min(len(name), 34)], "-")
	}
	b, _ := json.Marshal(map[string]any{
		"name": name, "url": home, "redirect_url": redirect, "public": false,
		"description":         "Runs jobs of GitHub Actions on your own machines with Runherd.",
		"default_permissions": permissions,
	})
	return string(b), action
}
