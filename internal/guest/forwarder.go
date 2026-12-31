package guest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const (
	cacheV1 = "/_apis/artifactcache/"
	cacheV2 = "/twirp/github.actions.results.api.v1.CacheService/"
	nowhere = "/_runherd/cache/nowhere" // takes any upload and throws it away

	maxCacheAnswer = 1 << 20 // they only hold keys and addresses
)

// Upstream is the body of POST /_runherd/upstream, with which a launcher says
// what it has taken out of the environment. The Authorization header carries the
// key from the launcher's file as a bearer token.
type Upstream struct {
	ResultsURL string     `json:"results_url,omitempty"` // ACTIONS_RESULTS_URL as the runner set it
	Proxy      api.Secret `json:"proxy,omitempty"`       // how the job would reach it
}

// github is where requests go that the agent does not serve.
type github struct{ origin, proxy *url.URL }

// forwarder is the server that the job's cache clients talk to.
type forwarder struct {
	forwarding
	lost    string // the file that says that something was thrown away
	log     *slog.Logger
	github  atomic.Pointer[github]
	volumes *volumes

	own               http.Handler
	toAgent, toGitHub *httputil.ReverseProxy
}

// startForwarder serves until ctx ends.
func (h *Helper) startForwarder(ctx context.Context) (*forwarder, error) {
	agent, err := url.Parse(h.Boot.AgentURL)
	if err != nil {
		return nil, err
	}
	// Job containers have a loopback address of their own, so they need another
	// one of this VM. Only Linux runs such containers. Elsewhere, listening on
	// more than the loopback address would only bring the firewall into play.
	host, bind := "127.0.0.1", "127.0.0.1"
	var vmIP string
	if !isLoopback(agent.Hostname()) {
		if addr, err := h.ownAddress(agentAddr(agent)); err == nil {
			vmIP = addr
			if runtime.GOOS == "linux" {
				host, bind = vmIP, ""
			}
		} else if runtime.GOOS == "linux" {
			return nil, err
		}
	}
	l, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(api.ForwarderPort)))
	if err != nil {
		// Whoever needs the address reads it from a file, so any other port will do.
		h.Log.Warn("the usual port of the cache forwarder is taken, using another one", "error", err)
		if l, err = net.Listen("tcp", net.JoinHostPort(bind, "0")); err != nil {
			return nil, err
		}
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	direct := []string{host, agent.Hostname(), api.CacheHost}
	if vmIP != "" && vmIP != host {
		direct = append(direct, vmIP)
	}
	f := newForwarder(agent, h.Boot.Token, forwarding{
		URL:    "http://" + net.JoinHostPort(host, port),
		Key:    api.Secret(rand.Text()),
		Direct: direct,
	}, filepath.Join(h.StateDir, lostFile), h.Log)
	srv := &http.Server{
		Handler: f, ReadHeaderTimeout: 10 * time.Second,
		ErrorLog: slog.NewLogLogger(h.Log.Handler(), slog.LevelDebug),
	}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	go func() {
		if err := srv.Serve(l); ctx.Err() == nil {
			h.Log.Error("the cache forwarder has stopped", "error", err)
		}
	}()
	return f, nil
}

func newForwarder(agent *url.URL, token api.Secret, self forwarding, lost string, log *slog.Logger) *forwarder {
	f := &forwarder{forwarding: self, lost: lost, log: log, volumes: newVolumes(agent.String(), token, log)}
	errorLog := slog.NewLogLogger(log.Handler(), slog.LevelDebug)
	cache := &url.URL{Scheme: agent.Scheme, Host: agent.Host, Path: "/guest/v1/cache/actions"}

	f.toAgent = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// The agent puts the host it was called by into the addresses it signs. It has to
			// be its own, which job containers reach too: they fetch and store directly.
			r.SetURL(cache)
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.Header.Set("X-Runherd-Token", token.Reveal())
		},
		Transport: agentTransport(),
		ErrorLog:  errorLog,
		ModifyResponse: func(r *http.Response) error {
			switch {
			case r.StatusCode >= 500, r.StatusCode == http.StatusUnauthorized, r.StatusCode == http.StatusNotFound:
				return fmt.Errorf("the agent answered %s", r.Status)
			}
			// GitHub's client ends the action without a word when an answer breaks off, so
			// it only gets complete ones.
			body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxCacheAnswer))
			if err != nil {
				return fmt.Errorf("the agent's answer broke off: %w", err)
			}
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			f.log.Warn("the cache is not available", "path", r.URL.Path, "error", err)
			f.miss(w, r)
		},
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // the only version in which any request can be upgraded
	f.toGitHub = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			origin := f.github.Load().origin
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = origin.Scheme, origin.Host, ""
			r.Out.URL.RawQuery = r.In.URL.RawQuery
		},
		Transport: &http.Transport{
			Proxy:               func(*http.Request) (*url.URL, error) { return f.github.Load().proxy, nil },
			DialContext:         (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true, // answers pass through as they are
			Protocols:           protocols,
		},
		FlushInterval: -1,
		ErrorLog:      errorLog,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			f.log.Warn("GitHub cannot be reached", "path", r.URL.Path, "error", err)
			http.Error(w, "Runherd could not pass this request on to GitHub: "+err.Error(), http.StatusBadGateway)
		},
	}

	mux := http.NewServeMux()
	mux.Handle("POST /_runherd/upstream", httpjson.Handle(log, f.setUpstream))
	mux.Handle("POST /_runherd/volumes/restore", httpjson.Handle(log, f.restore))
	mux.Handle("POST /_runherd/volumes/save", httpjson.Handle(log, f.save))
	mux.HandleFunc("PUT "+nowhere, f.throwAway)
	f.own = mux
	return f
}

func agentTransport() *http.Transport {
	return &http.Transport{
		Proxy:       nil, // the agent is on the other end of a virtual cable
		DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		// An agent may have to ask the server, but clients do not wait forever either.
		ResponseHeaderTimeout: time.Minute,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
	}
}

func (f *forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Some clients join the address and the path with one slash too many.
	path := "/" + strings.TrimLeft(r.URL.Path, "/")
	switch {
	case strings.HasPrefix(path, "/_runherd/"):
		f.own.ServeHTTP(w, r)
	case strings.HasPrefix(path, cacheV1), strings.HasPrefix(path, cacheV2):
		r.URL.Path, r.URL.RawPath = path, ""
		f.toAgent.ServeHTTP(w, r)
	case f.github.Load() == nil:
		http.Error(w, "Runherd does not know yet where to pass this request on to", http.StatusBadGateway)
	default:
		// An answer may begin before the request has ended. HTTP/2 always allows that.
		_ = http.NewResponseController(w).EnableFullDuplex()
		f.toGitHub.ServeHTTP(w, r)
	}
}

// setUpstream remembers where GitHub is. All actions of a job say the same.
func (f *forwarder) setUpstream(r *http.Request) (any, error) {
	if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(f.Key)) != 1 {
		return nil, httpjson.Errorf(api.CodeUnauthorized, "only the job in this VM may do this")
	}
	var up Upstream
	if err := httpjson.Read(r, &up); err != nil {
		return nil, err
	}
	if up.ResultsURL == "" {
		return nil, nil
	}
	var g github
	var err error
	if g.origin, err = url.Parse(up.ResultsURL); err != nil || g.origin.Host == "" || !strings.HasPrefix(g.origin.Scheme, "http") {
		return nil, httpjson.Errorf(api.CodeBadRequest, "results_url is not a web address")
	}
	if "http://"+g.origin.Host == f.URL {
		return nil, httpjson.Errorf(api.CodeBadRequest, "results_url is this forwarder, not GitHub")
	}
	if up.Proxy != "" {
		if g.proxy, err = url.Parse(up.Proxy.Reveal()); err != nil {
			return nil, httpjson.Errorf(api.CodeBadRequest, "proxy is not a web address")
		}
	}
	f.github.Store(&g)
	return nil, nil
}

// miss says that nothing is in the cache and nothing can be stored, in the words
// that GitHub's clients accept as normal. They would repeat a request that failed
// for a minute before they carry on without the cache.
func (f *forwarder) miss(w http.ResponseWriter, r *http.Request) {
	const reason = "Runherd's cache is not available"
	h, v2 := w.Header(), strings.Contains(r.URL.Path, cacheV2)
	reads := r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/GetCacheEntryDownloadURL")
	switch {
	case !reads && api.StrictCacheClient(r.UserAgent()):
		f.throwAway(w, r)
	case v2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/protobuf"):
		// An empty message is one in which nothing is set, "ok" least of all.
		h.Set("Content-Type", "application/protobuf")
	case v2:
		h.Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":false,"message":"`+reason+`"}`)
	case r.Method == http.MethodGet:
		w.WriteHeader(http.StatusNoContent)
	default:
		h.Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"message":"`+reason+`"}`)
	}
}

// throwAway tells a strict client that it has saved an entry. The answer has what
// each of its requests needs: where to upload to in both versions of the protocol,
// and what Azure says of an upload. The job's log tells the truth at the end.
func (f *forwarder) throwAway(w http.ResponseWriter, r *http.Request) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	if err := os.WriteFile(f.lost, nil, 0o644); err != nil {
		f.log.Warn("the job's log will not say that its cache was not saved", "error", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Ms-Request-Id", "none") // BuildKit crashes without one
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"ok":true,"signed_upload_url":%q,"cacheId":-1}`, f.URL+nowhere)
}

func bearer(r *http.Request) api.Secret {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return api.Secret(token)
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func agentAddr(u *url.URL) string {
	if u.Port() != "" {
		return u.Host
	}
	port := "80"
	if strings.EqualFold(u.Scheme, "https") {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// ownAddress returns the address under which this VM talks to the agent.
func (h *Helper) ownAddress(agent string) (string, error) {
	if n := h.Boot.Network; n != nil {
		// The card may have others as well, for the moment.
		address, _, _ := strings.Cut(n.Address, "/")
		return address, nil
	}
	c, err := net.Dial("udp", agent) // sends nothing
	if err != nil {
		return "", errors.Join(errors.New("find out this machine's own address"), err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
