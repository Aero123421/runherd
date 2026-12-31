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

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/id"
)

// ConnectOptions say which GitHub App to make.
type ConnectOptions struct {
	URL          string           // of GitHub, https://github.com if empty
	Organization string           // empty for the person's own account
	Name         string           // of the App; empty lets Connect suggest one
	Open         func(url string) // starts a browser, if there is one, and returns at once
	Out          io.Writer        // what the person should know
	// Save hands GitHub's code for the new App to the server.
	Save func(context.Context, api.ConnectGitHubRequest) (api.App, error)
}

// connectFor is how long Connect waits for the person. GitHub's code is good for
// an hour as well.
const connectFor = time.Hour

// The form needs no click where scripts run.
var connectPage = template.Must(template.New("").Parse(`<!doctype html>
<html lang="en">
<meta charset="utf-8">
<title>Runherd: connect GitHub</title>
{{if .Problem}}<p>The App is not connected yet: {{.Problem}}
<p>Reload this page to try again. If that does not help, delete the new App in its settings at GitHub and
<a href="{{.Start}}">start over</a>.
{{else}}<p>GitHub asks you next to create an App for Runherd.
<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button>Go on to GitHub</button>
</form>
<script>document.forms[0].submit()</script>
{{end}}`))

// Connect makes a GitHub App. A page on this computer sends the browser to GitHub
// with everything filled in; when the person agrees there, GitHub sends it back
// with a code that stands for the App's key. Once that is saved, the browser goes
// on to where the App gets installed.
//
// https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest
func Connect(ctx context.Context, o ConnectOptions) (api.App, error) {
	none := api.App{}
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

	mux := http.NewServeMux()
	show := func(w http.ResponseWriter, status int, data map[string]string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_ = connectPage.Execute(w, data)
	}
	mux.HandleFunc("GET /"+secret, func(w http.ResponseWriter, r *http.Request) {
		show(w, http.StatusOK, map[string]string{"Action": action + "?state=" + secret, "Manifest": manifest})
	})
	saved := make(chan api.App, 1)
	mux.HandleFunc("GET /created", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.FormValue("state")), []byte(secret)) != 1 {
			http.Error(w, "This link belongs to an earlier attempt.", http.StatusForbidden)
			return
		}
		// This goes on when the browser does not wait for it.
		app, err := o.Save(ctx, api.ConnectGitHubRequest{Name: o.Name, URL: github, Code: api.Secret(r.FormValue("code"))})
		if err != nil {
			fmt.Fprintf(o.Out, "The App is not connected yet: %v\nReload the page in your browser to try again.\n\n", err)
			show(w, http.StatusBadGateway, map[string]string{"Problem": err.Error(), "Start": start})
			return
		}
		http.Redirect(w, r, app.InstallURL, http.StatusSeeOther)
		select {
		case saved <- app:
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
	o.Open(start)
	select {
	case app := <-saved:
		fmt.Fprintf(o.Out, "GitHub has created the App %s. Now choose where to install it:\n\n  %s\n\n", app.Slug, app.InstallURL)
		return app, nil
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

// CreatedApp is GitHub's answer to the code. It has more secrets, for webhooks and
// for signing people in, which are of no use here.
type CreatedApp struct {
	ID       int64      `json:"id"`
	Slug     string     `json:"slug"`
	ClientID string     `json:"client_id"`
	PEM      api.Secret `json:"pem"`
	HTMLURL  string     `json:"html_url"`
}

// Trade gets the App that a code from Connect stands for. GitHub answers each code
// only once.
func Trade(ctx context.Context, github, code string, client *http.Client) (CreatedApp, error) {
	var app CreatedApp
	_, err := newREST(App{URL: github}, client).do(ctx, http.MethodPost, "/app-manifests/"+url.PathEscape(code)+"/conversions", "", &app)
	if e, ok := errors.AsType[*url.Error](err); ok {
		err = e.Err // without the address, which has the code in it
	}
	if err == nil && (app.ClientID == "" || app.PEM == "") {
		err = errors.New("its answer has no key")
	}
	return app, err
}

// newApp describes the App to GitHub, and says where to submit that.
//
// It asks for no more than what is used. Runners of an organization need one
// permission that has nothing to do with its code. (Targeting individual
// repositories of an organization via policy.only uses the repository runner
// API and therefore requires granting administration: write separately, plus
// actions: read to skip repositories without workflows.) A personal account has
// no runners of its own, only its repositories do, and GitHub lets an App
// manage those only as an administrator of the repository; reading Actions tells
// which repositories have workflows at all. Every App may read metadata.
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
