package gitlab

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
	"text/template"

	"runherd/internal/api"
)

// RunnerOptions is what RunnerConfig has to know.
type RunnerOptions struct {
	URL        string // of GitLab, https://gitlab.com when empty
	Group      string // name of the runner, too
	Size       string
	Platform   api.Platform // of the size
	AccessFile string       // where the access string is on gitlab-runner's machine
	MaxVMs     int          // 10 when 0
	Cache      *api.GitLabCacheResponse
}

// RunnerConfig returns a [[runners]] section for gitlab-runner's config.toml. The
// runner's token is left out, because GitLab shows it only to whoever creates the
// runner there.
func RunnerConfig(o RunnerOptions) string {
	o.URL, o.MaxVMs = cmp.Or(o.URL, "https://gitlab.com"), cmp.Or(o.MaxVMs, 10)
	var b strings.Builder
	if err := runnerConfig.Execute(&b, o); err != nil {
		panic(err) // the template and its data are ours
	}
	return b.String()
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
  executor = "instance" # jobs run in the VM itself
{{- if eq .Platform.OS "linux"}}
  # For jobs with "image:", use the executor "docker-autoscaler" and add a section
  # [runners.docker] with the image for jobs that name none, such as image = "alpine".
{{- end}}
{{- if eq .Platform.OS "windows"}}
  shell = "powershell" # or "pwsh"
  environment = ["FF_USE_POWERSHELL_PATH_RESOLVER=1"] # for a gitlab-runner that is not on Windows
{{- else}}
  shell = "bash"
{{- end}}

  [runners.autoscaler]
    plugin = "fleeting-plugin-runherd" # must be in the PATH of gitlab-runner
    capacity_per_instance = 1 # every job gets a VM of its own ...
    max_use_count = 1         # ... that nothing ran in before
    max_instances = {{.MaxVMs}} # no more than gitlab.max_vms in Runherd's configuration

    [runners.autoscaler.plugin_config]
      access_file = {{q .AccessFile}} # only gitlab-runner's user should be able to read it
      group = {{q .Group}} # every [[runners]] section needs another one
      size = {{q .Size}}

    [[runners.autoscaler.policy]]
      idle_count = 0 # how many VMs wait for jobs, so that these start faster
      idle_time = "5m0s"
{{- with .Cache}}

  [runners.cache]
    Type = "s3"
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
