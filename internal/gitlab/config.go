package gitlab

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"text/template"

	"github.com/Aero123421/runherd/internal/api"
)

// RunnerOptions is what RunnerConfig has to know.
type RunnerOptions struct {
	URL      string // of GitLab
	Group    string // name of the runner, too
	Size     string
	Platform api.Platform // of the size
	Access   api.Secret   // the access string for the plugin
	MaxVMs   int
	Cache    *api.GitLabCacheResponse
}

// RunnerConfig returns a [[runners]] section for gitlab-runner's config.toml. The
// runner's token is left out, because GitLab shows it only to whoever creates the
// runner there.
func RunnerConfig(o RunnerOptions) string {
	var b strings.Builder
	if err := runnerConfig.Execute(&b, o); err != nil {
		panic(err) // the template and its data are ours
	}
	return b.String()
}

// Place is where the cache of one GitLab lies. Every GitLab counts its projects
// from 1, so without it two of them would share their caches.
func (o RunnerOptions) Place() string {
	u, err := url.Parse(o.URL)
	if err != nil {
		return ""
	}
	return strings.Trim(u.Host+u.Path, "/")
}

// tomlString quotes s. What JSON makes of a string means the same in TOML.
func tomlString(s string) (string, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(s)
	return strings.TrimSpace(b.String()), err
}

var runnerConfig = template.Must(template.New("").Funcs(template.FuncMap{"q": tomlString}).Parse(
	`# For gitlab-runner's config.toml. Also set "concurrent" at the top of that file to
# {{.MaxVMs}} or more: it is how many jobs all runners in it may run together.
[[runners]]
  name = {{q .Group}}
  url = {{q .URL}}
  token = "glrt-..." # GitLab shows it when you create the runner there
  request_concurrency = 4 # ask for several jobs at a time
{{- if eq .Platform.OS "linux"}}
  executor = "docker-autoscaler" # jobs run in containers; "instance" runs them in the VM itself
  # With "instance", jobs can only save a cache when these are set:
  # builds_dir = "/home/runner/builds"
  # cache_dir = "/home/runner/cache"

  [runners.docker]
    image = "ubuntu:24.04" # for jobs that name none
    privileged = true # for Docker in Docker; the VM keeps the job apart from everything else
{{- else}}
  executor = "instance" # jobs run in the VM itself
{{- end}}
{{- if eq .Platform.OS "macos"}}
  builds_dir = "/Users/Shared/builds" # without a whole path, jobs cannot save a cache
  cache_dir = "/Users/Shared/cache"
{{- else if eq .Platform.OS "windows"}}
  shell = "powershell" # or "pwsh"
  environment = ["FF_USE_POWERSHELL_PATH_RESOLVER=1"] # for a gitlab-runner that is not on Windows
{{- end}}

  [runners.autoscaler]
    plugin = "fleeting-plugin-runherd" # must be in the PATH of gitlab-runner
    capacity_per_instance = 1 # every job gets a VM of its own ...
    max_use_count = 1         # ... that nothing ran in before
    max_instances = {{.MaxVMs}} # no more than gitlab.max_vms in Runherd's configuration
    update_interval_when_expecting = "250ms" # how soon a VM that has started is used

    [runners.autoscaler.plugin_config]
      access = {{q .Access.Reveal}}
      group = {{q .Group}} # every [[runners]] section needs another one
      size = {{q .Size}}

    [[runners.autoscaler.policy]]
      idle_count = 0 # how many VMs wait for jobs, so that these start faster
      idle_time = "5m0s"
{{- with .Cache}}

  [runners.cache]
    Type = "s3"
    Path = {{q $.Place}} # projects of another GitLab may have the same numbers
    Shared = true # with the other runners that use this cache

    [runners.cache.s3]
      ServerAddress = {{q .ServerAddress}} # inside the VMs, nobody else needs to reach it
      BucketName = {{q .Bucket}}
      BucketLocation = {{q .Region}}
      AccessKey = {{q .AccessKey}}
      SecretKey = {{q .SecretKey.Reveal}}
      Insecure = true # plain HTTP, which stays on the VM's machine
      PathStyle = true
{{- end}}
`))
