package cli

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/gitlab"
	"github.com/Aero123421/runherd/internal/host"
	"github.com/Aero123421/runherd/internal/image"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// --- images

func (c *cli) imageCommand() *cobra.Command {
	list := command("list", "List images and where they are ready", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "images", func(list []api.Image) {
			rows := make([][]string, 0, len(list))
			for _, i := range list {
				state, runner := "not in use", ""
				if i.Active {
					state = "in use"
				} else if i.Usable {
					state = "can be activated"
				}
				if i.Manifest != nil {
					runner = i.Manifest.RunnerVersion
				}
				where := make([]string, 0, len(i.Machines))
				for _, m := range i.Machines {
					text := m.Machine + ": " + m.Phase
					if m.Message != "" {
						text += " (" + m.Message + ")"
					}
					where = append(where, text)
				}
				rows = append(rows, []string{i.Name, i.ID, state, ago(i.CreatedAt), runner, strings.Join(where, ", ")})
			}
			c.table("IMAGE BUILD STATE MADE RUNNER MACHINES", rows)
		})
	})
	build := command("build NAME", "Make a new build now instead of waiting for the weekly one", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		if err := c.call(ctx, http.MethodPost, "images/"+seg(args[0])+"/build", struct{}{}, nil); err != nil {
			return err
		}
		return c.print(struct {
			Name    string `json:"name"`
			Started bool   `json:"started"`
		}{args[0], true}, func() {
			c.line("A new build of %s starts soon. `runherd image list` shows how far it is.", args[0])
		})
	})
	activate := command("activate BUILD", "Use this build from now on, for example one that was imported", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		var i api.Image
		if err := c.call(ctx, http.MethodPost, "images/"+seg(args[0])+"/activate", struct{}{}, &i); err != nil {
			return err
		}
		return c.print(i, func() { c.line("New VMs use this build of %s from now on.", i.Name) })
	})
	var file string
	load := command("import NAME FILE", "Give an image made by hand to the agent on this machine", cobra.ExactArgs(2), func(ctx context.Context, args []string) error {
		cfg, err := config.LoadAgent(file)
		if err != nil {
			return err
		}
		if err := image.Import(ctx, host.ImageDir(cfg), args[0], args[1]); err != nil {
			return err
		}
		return c.print(struct {
			Name     string `json:"name"`
			File     string `json:"file"`
			Imported bool   `json:"imported"`
		}{args[0], args[1], true}, func() {
			c.line("The agent takes it from here. When `runherd image list` shows it, start using it with `runherd image activate`.")
		})
	})
	load.Flags().StringVar(&file, "config", config.DefaultFile("agent"), "the agent's configuration")
	return group("image", "What VMs boot from", list, build, activate, load)
}

// --- GitHub and GitLab

func (c *cli) githubCommand() *cobra.Command {
	var o github.ConnectOptions
	connect := command("connect", "Connect your account or an organization, in a browser", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return c.connectGitHub(ctx, o)
	})
	connectFlags(connect, &o)
	list := command("list", "List the connected GitHub Apps", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "apps", func(list []api.App) {
			rows := make([][]string, 0, len(list))
			for _, a := range list {
				since := cmp.Or(ago(a.CreatedAt), "in server.yaml")
				if a.Disconnecting {
					since = "disconnecting"
				}
				rows = append(rows, []string{a.Name, a.ID, a.URL, count(a.Targets, "target", "targets"), since})
			}
			c.table("NAME ID GITHUB SERVES CONNECTED", rows)
		})
	})
	remove := command("remove ID", "Forget a GitHub App; delete it at GitHub as well", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		if err := c.call(ctx, http.MethodDelete, "apps/"+seg(args[0]), nil, nil); err != nil {
			return err
		}
		return c.print(struct {
			ID      string `json:"id"`
			Removed bool   `json:"removed"`
		}{args[0], true}, func() {
			c.line("It takes no new jobs. When `runherd github list` no longer shows it, the last one has ended:")
			c.line("then delete the App in its settings at GitHub.")
		})
	})
	var runnerGroup string
	var confirm bool
	resolve := command("resolve-pending TARGET LABEL", "Confirm the runner group of an interrupted legacy scale set creation", cobra.ExactArgs(2), func(ctx context.Context, args []string) error {
		if !confirm {
			return errors.New("pass --confirm after checking GitHub and confirming the runner group")
		}
		req := api.ResolvePendingScaleSetRequest{Target: args[0], Label: args[1], Group: runnerGroup, Confirmed: true}
		if err := c.call(ctx, http.MethodPost, "github/pending/resolve", req, nil); err != nil {
			return err
		}
		return c.print(struct {
			Target   string `json:"target"`
			Label    string `json:"label"`
			Group    string `json:"group,omitempty"`
			Resolved bool   `json:"resolved"`
		}{args[0], args[1], runnerGroup, true}, func() {
			c.line("Recorded the verified runner group for %s (%s). Reconciliation will check that group without adopting, updating, or deleting any remote scale set.", args[0], args[1])
		})
	})
	resolve.Flags().StringVar(&runnerGroup, "group", "", "verified runner group (required for organizations; defaults to \"default\" for repositories)")
	resolve.Flags().BoolVar(&confirm, "confirm", false, "confirm that you checked GitHub and verified the runner group")
	return group("github", "The connection to GitHub", connect, list, remove, resolve)
}

func connectFlags(cmd *cobra.Command, o *github.ConnectOptions) {
	cmd.Flags().StringVar(&o.Organization, "org", "", "an organization instead of your own account")
	cmd.Flags().StringVar(&o.URL, "url", "https://github.com", "the address of your GitHub Enterprise Server")
	cmd.Flags().StringVar(&o.Name, "app-name", "", "name of the GitHub App")
}

func (c *cli) connectGitHubApp(ctx context.Context, o github.ConnectOptions) (api.App, error) {
	// Before anything is made at GitHub: the server only answers people who may also
	// connect Apps.
	var apps []api.App
	if err := c.call(ctx, http.MethodGet, "apps", nil, &apps); err != nil {
		return api.App{}, err
	}
	if o.Name != "" && slices.ContainsFunc(apps, func(a api.App) bool { return a.Name == o.Name }) {
		return api.App{}, fmt.Errorf("there is already a GitHub App named %s, choose another --app-name", o.Name)
	}
	o.Open, o.Out = openBrowser, c.noteOut()
	o.Save = func(ctx context.Context, req api.ConnectGitHubRequest) (a api.App, err error) {
		err = c.call(ctx, http.MethodPost, "apps", req, &a)
		return a, err
	}
	return github.Connect(ctx, o)
}

func (c *cli) connectGitHub(ctx context.Context, o github.ConnectOptions) error {
	a, err := c.connectGitHubApp(ctx, o)
	if err != nil {
		return err
	}
	return c.print(a, func() { c.line("GitHub is connected as %s.", a.Name) })
}

var (
	gitlabGroupNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
	gitlabTokenBadChar = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// gitlabTokenName produces a server-accepted token name (<=63 chars,
// [A-Za-z0-9._-]) for any valid GitLab group name, preserving the simple
// format when the group already fits without slashes.
func gitlabTokenName(group string, now time.Time) string {
	stamp := now.Format("20060102-150405")
	const prefix = "gitlab-"
	const maxLen = 63
	if !strings.Contains(group, "/") && len(prefix)+len(group)+1+len(stamp) <= maxLen {
		return prefix + group + "-" + stamp
	}
	sum := sha256.Sum256([]byte(group))
	hash := hex.EncodeToString(sum[:4])
	slug := strings.Trim(gitlabTokenBadChar.ReplaceAllString(group, "-"), "._-")
	room := maxLen - len(prefix) - 1 - len(hash) - 1 - len(stamp)
	if len(slug) > room {
		slug = strings.TrimRight(slug[:room], "._-")
	}
	if slug == "" {
		return prefix + hash + "-" + stamp
	}
	return prefix + slug + "-" + hash + "-" + stamp
}

func validateGitLabURL(raw string) (*url.URL, error) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return nil, errors.New("--url: needs the whole address of your GitLab, such as https://gitlab.example.com")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("--url: needs the whole address of your GitLab, such as https://gitlab.example.com")
	}
	if strings.HasPrefix(u.Host, "[") && !strings.Contains(u.Hostname(), ":") {
		return nil, errors.New("--url: needs the whole address of your GitLab, such as https://gitlab.example.com")
	}
	if u.User != nil {
		return nil, errors.New("--url: must not contain credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("--url: must not have a query or fragment")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("--url: has an empty port")
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.ParseUint(portStr, 10, 16)
		if err != nil || p == 0 || strconv.FormatUint(p, 10) != portStr {
			return nil, errors.New("--url: must use a TCP port between 1 and 65535")
		}
	}
	return u, nil
}

func (c *cli) gitlabCommand() *cobra.Command {
	var o gitlab.RunnerOptions
	var allowHTTP bool
	conf := command("config", "Print the configuration for gitlab-runner", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		u, err := validateGitLabURL(o.URL)
		if err != nil {
			return err
		}
		if u.Scheme == "http" {
			if !allowHTTP {
				return errors.New("--url: GitLab must use https:// (pass --allow-insecure-http only on a trusted private network)")
			}
			c.warn("warning: using insecure http:// URL %s; runner tokens and job data will be sent unencrypted", u.Redacted())
		}
		if !gitlabGroupNameRe.MatchString(o.Group) {
			return errors.New("--group: needs a name of up to 100 letters, digits, dots, dashes, underscores and slashes")
		}
		var sizes []api.Size
		if err := c.call(ctx, http.MethodGet, "sizes", nil, &sizes); err != nil {
			return err
		}
		i := slices.IndexFunc(sizes, func(s api.Size) bool { return s.Name == o.Size })
		if i < 0 {
			return fmt.Errorf("there is no size %s, `runherd size list` shows the ones there are", o.Size)
		}
		o.Platform = sizes[i].Platform
		o.Cache = &api.GitLabCacheResponse{}
		if err := c.call(ctx, http.MethodGet, "gitlab/cache", nil, o.Cache); err != nil {
			return err
		}
		var t api.CreateTokenResponse
		req := api.CreateTokenRequest{
			Name: gitlabTokenName(o.Group, time.Now()),
			Role: api.RoleGitLab, Targets: []string{o.Group}, TTLSeconds: int64((365 * config.Day).Seconds()),
		}
		if err := c.call(ctx, http.MethodPost, "tokens", req, &t); err != nil {
			return err
		}
		o.Access = t.Secret
		cfgText := gitlab.RunnerConfig(o)
		if c.json {
			return c.print(struct {
				URL      string                   `json:"url"`
				Group    string                   `json:"group"`
				Size     string                   `json:"size"`
				Platform api.Platform             `json:"platform"`
				MaxVMs   int                      `json:"max_vms"`
				Access   api.Secret               `json:"access"`
				Cache    *api.GitLabCacheResponse `json:"cache,omitempty"`
				Config   string                   `json:"config"`
			}{o.URL, o.Group, o.Size, o.Platform, o.MaxVMs, o.Access, o.Cache, cfgText}, nil)
		}
		_, err = fmt.Fprint(c.out, cfgText)
		c.setWriteErr(err)
		return err
	})
	conf.Long = "Prints a [[runners]] section for gitlab-runner's config.toml. It contains two secrets: an access token\n" +
		"that is valid for a year, and the key of the cache."
	conf.Flags().StringVar(&o.URL, "url", "https://gitlab.com", "the address of your GitLab")
	conf.Flags().BoolVar(&allowHTTP, "allow-insecure-http", false, "allow plain http:// for --url (only on a trusted private network)")
	conf.Flags().StringVar(&o.Size, "size", "runherd-linux", "size of the VMs")
	conf.Flags().StringVar(&o.Group, "group", "gitlab", "a name for these VMs, another one for every section")
	conf.Flags().IntVar(&o.MaxVMs, "max", 10, "how many VMs there may be at a time")
	return group("gitlab", "The connection to GitLab", conf)
}

// --- access

func parseValidSeconds(raw string) (int64, error) {
	ttl, err := config.ParseDuration(raw)
	if err != nil {
		return 0, err
	}
	d := ttl.D()
	if d < time.Second {
		return 0, errors.New("--valid: must be at least 1s")
	}
	return int64(d / time.Second), nil
}

func (c *cli) tokenCommand() *cobra.Command {
	var role, valid string
	var targets []string
	create := command("create NAME", "Make an access token for a person or a program", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		ttlSeconds, err := parseValidSeconds(valid)
		if err != nil {
			return err
		}
		var t api.CreateTokenResponse
		req := api.CreateTokenRequest{Name: args[0], Role: api.Role(role), Targets: targets, TTLSeconds: ttlSeconds}
		if err := c.call(ctx, http.MethodPost, "tokens", req, &t); err != nil {
			return err
		}
		return c.print(t, func() {
			c.line("%s", t.Secret.Reveal())
			c.line("\nThis is shown only once and works until %s. Use it with `runherd login` or as %s.", t.Token.ExpiresAt.Local().Format(time.DateOnly), client.Env)
		})
	})
	create.Flags().StringVar(&role, "role", "viewer", "viewer, operator, admin or gitlab")
	create.Flags().StringSliceVar(&targets, "target", nil, "only for these targets")
	create.Flags().StringVar(&valid, "valid", "90d", "how long it works (at least 1s)")
	list := command("list", "List access tokens", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return show(ctx, c, "tokens", func(list []api.Token) {
			rows := make([][]string, 0, len(list))
			for _, t := range list {
				rows = append(rows, []string{t.ID, t.Name, string(t.Role), strings.Join(t.Targets, " "), t.CreatedBy, ago(t.UsedAt), t.ExpiresAt.Local().Format(time.DateOnly)})
			}
			c.table("ID NAME ROLE TARGETS MADE-BY USED EXPIRES", rows)
		})
	})
	remove := command("delete ID", "Delete an access token", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		if err := c.call(ctx, http.MethodDelete, "tokens/"+seg(args[0]), nil, nil); err != nil {
			return err
		}
		return c.print(struct {
			ID      string `json:"id"`
			Deleted bool   `json:"deleted"`
		}{args[0], true}, func() {
			c.line("The token no longer works.")
		})
	})
	return group("token", "Access tokens for people and programs", create, list, remove)
}

func (c *cli) auditCommand() *cobra.Command {
	var limit int
	var after int64
	var list *cobra.Command
	list = command("list", "List what people did, oldest first (newest entries unless --after is set)", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		q := url.Values{"limit": {strconv.Itoa(limit)}}
		if list.Flags().Changed("after") {
			if after < 0 {
				return errors.New("--after: must be 0 or greater")
			}
			q.Set("after", strconv.FormatInt(after, 10))
		}
		return show(ctx, c, "audit?"+q.Encode(), func(list []api.AuditEvent) {
			rows := make([][]string, 0, len(list))
			for _, e := range list {
				detail := ""
				if len(e.Detail) > 0 {
					b, _ := json.Marshal(e.Detail)
					detail = string(b)
				}
				rows = append(rows, []string{strconv.FormatInt(e.Seq, 10), e.At.Local().Format(time.DateTime), e.Actor, e.Action, e.Object, detail})
			}
			c.table("NO TIME WHO DID TO DETAILS", rows)
		})
	})
	list.Flags().IntVar(&limit, "limit", 50, "how many")
	list.Flags().Int64Var(&after, "after", 0, "only events after this number, oldest first")
	verify := command("verify", "Check that nobody changed or removed an entry", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		var v api.AuditVerifyResponse
		if err := c.call(ctx, http.MethodGet, "audit/verify", nil, &v); err != nil {
			return err
		}
		if err := c.print(v, func() {
			if v.Problem == "" {
				c.line("All %d entries are intact.", v.Checked)
			}
		}); err != nil {
			return err
		}
		if v.Problem != "" {
			return errors.New(v.Problem)
		}
		return nil
	})
	return group("audit", "The record of everything people did", list, verify)
}

// secret returns an argument, or a line of the standard input for "-": arguments
// can be seen by everybody on the machine while the command runs.
func (c *cli) secret(ctx context.Context, arg string) (string, error) {
	if arg != "-" {
		return arg, nil
	}
	restore, disabled, err := disableEcho(c.in)
	if err != nil {
		return "", err
	}
	if disabled {
		defer func() {
			restore()
			_, _ = fmt.Fprintln(c.noteOut())
		}()
	}
	line := make(chan string, 1)
	go func() { // because nothing ends a read from a terminal
		text, _ := bufio.NewReader(c.in).ReadString('\n')
		line <- strings.TrimSpace(text)
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case text := <-line:
		if text != "" {
			return text, nil
		}
	}
	return "", errors.New("nothing was entered")
}

func (c *cli) loginCommand() *cobra.Command {
	return command("login", "Use a server that runs somewhere else", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		if _, err := fmt.Fprintln(c.noteOut(), "Paste an access token. `runherd token create` makes one on the server."); err != nil && !c.json {
			c.setWriteErr(err)
			return err
		}
		text, err := c.secret(ctx, "-")
		if err != nil {
			return err
		}
		a, err := pki.ParseAccess(text)
		if err != nil {
			return err
		}
		who, err := client.Get[api.WhoAmI](ctx, client.New(a), "whoami")
		if err != nil {
			return err
		}
		if err := client.Save(a); err != nil {
			return err
		}
		return c.print(who, func() { c.line("You are %s with the role %s.", who.Name, who.Role) })
	})
}

func (c *cli) logoutCommand() *cobra.Command {
	return command("logout", "Forget the access token of this account", cobra.NoArgs, func(context.Context, []string) error {
		if err := client.Forget(); err != nil {
			return err
		}
		return c.print(struct {
			LoggedOut bool `json:"logged_out"`
		}{true}, nil)
	})
}

func uiSSHForward(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || !isLoopbackHost(u.Hostname()) {
		return "", false
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", false
		}
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil && addr.Is6() {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("ssh -N -L %s:%s:%s SERVER", port, host, port), true
}

func isLoopbackHost(host string) bool {
	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func (c *cli) uiCommand() *cobra.Command {
	return command("ui", "Open the web interface", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		var l api.LoginLinkResponse
		if err := c.call(ctx, http.MethodPost, "login-link", struct{}{}, &l); err != nil {
			return err
		}
		return c.print(l, func() {
			c.line("The web interface is at this address, which works once, until %s:\n\n  %s", l.ExpiresAt.Local().Format("15:04"), l.URL.Reveal())
			if cmd, ok := uiSSHForward(l.URL.Reveal()); ok {
				c.line("\nIf your browser is not on the server itself, run this first where it is:\n\n  %s", cmd)
			}
			openBrowser(l.URL.Reveal())
		})
	})
}

// openBrowser opens an address where there is a desktop. It is on the screen as well,
// because nobody can tell whether that works.
func openBrowser(address string) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return
	}
	name, args := "xdg-open", []string{address}
	switch {
	case runtime.GOOS == "darwin":
		name = "open"
	case runtime.GOOS == "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", address}
	case os.Geteuid() == 0, os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "":
		return
	}
	cmd := exec.Command(name, args...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return strings.EqualFold(k, client.Env)
	})
	_ = cmd.Start() // some only end together with the browser
}

// --- backup

var requiredPKIKeys = []string{"pki.ca", "pki.signing"}

func (c *cli) backupCommand() *cobra.Command {
	var file string
	cmd := command("backup FILE", "Copy the database of the server on this machine, also while it runs", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		cfg, err := config.LoadServer(file)
		if err != nil {
			return err
		}
		if cfg.Database != "" {
			return errors.New("this server keeps its data in PostgreSQL, use pg_dump")
		}
		if err := store.CopyChecked(ctx, cfg.DataDir, args[0], checkRunherdSnapshot); err != nil {
			return err
		}
		return c.print(struct {
			File          string `json:"file"`
			Complete      bool   `json:"complete"`
			MasterKeyFile string `json:"master_key_file,omitempty"`
		}{args[0], true, cfg.MasterKey.File}, func() {
			c.line("%s is complete.", args[0])
			if cfg.MasterKey.File != "" {
				c.line("Its secrets can only be read with the master key. Keep a copy of %s somewhere else.", cfg.MasterKey.File)
			}
		})
	})
	cmd.PersistentFlags().StringVar(&file, "config", config.DefaultFile("server"), "the server's configuration")
	verify := command("verify FILE", "Check a standalone SQLite backup, its schema, and the configured master key", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		cfg, err := config.LoadServer(file)
		if err != nil {
			return err
		}
		if cfg.Database != "" {
			return errors.New("this server keeps its data in PostgreSQL; backup verify only checks SQLite snapshots")
		}
		var ca *pki.CA
		if err := store.VerifySnapshot(ctx, args[0], func(ctx context.Context, s *store.Store) error {
			box, err := secrets.Open(ctx, cfg.MasterKey, false)
			if err != nil {
				return fmt.Errorf("backup verify requires the existing master key: %w", err)
			}
			ca, err = pki.OpenExisting(ctx, s, box)
			return err
		}); err != nil {
			return err
		}
		res := struct {
			File          string `json:"file"`
			Valid         bool   `json:"valid"`
			CAFingerprint string `json:"ca_fingerprint"`
		}{args[0], true, ca.Fingerprint()}
		return c.print(res, func() {
			c.line("%s is valid (CA %s).", args[0], res.CAFingerprint)
		})
	})
	cmd.AddCommand(verify)
	return cmd
}

func checkRunherdSnapshot(ctx context.Context, path string) error {
	s, err := store.OpenExisting(ctx, "", path)
	if err != nil {
		return err
	}
	err = checkRequiredPKIRecords(ctx, s)
	return errors.Join(err, s.Close())
}

func checkRequiredPKIRecords(ctx context.Context, s *store.Store) error {
	for _, key := range requiredPKIKeys {
		val, err := s.Get(ctx, key)
		if errors.Is(err, store.ErrNotFound) || (err == nil && len(val) == 0) {
			return fmt.Errorf("backup snapshot is missing %s (uninitialized or incomplete Runherd database)", key)
		}
		if err != nil {
			return fmt.Errorf("check backup snapshot %s: %w", key, err)
		}
	}
	return nil
}
