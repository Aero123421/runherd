package gitlab

import (
	"strings"
	"testing"

	"runherd/internal/api"
)

func TestRunnerConfig(t *testing.T) {
	const linux = `# For gitlab-runner's config.toml. Also set "concurrent" at the top of that file to
# 10 or more: it is how many jobs all runners in it may run together.
[[runners]]
  name = "big"
  url = "https://gitlab.com"
  token = "glrt-..." # GitLab shows it when you create the runner there
  request_concurrency = 4 # ask for several jobs at a time
  executor = "instance" # jobs run in the VM itself
  # For jobs with "image:", use the executor "docker-autoscaler" and add a section
  # [runners.docker] with the image for jobs that name none, such as image = "alpine".
  shell = "bash"

  [runners.autoscaler]
    plugin = "fleeting-plugin-runherd" # must be in the PATH of gitlab-runner
    capacity_per_instance = 1 # every job gets a VM of its own ...
    max_use_count = 1         # ... that nothing ran in before
    max_instances = 10 # no more than gitlab.max_vms in Runherd's configuration

    [runners.autoscaler.plugin_config]
      access_file = "/etc/gitlab-runner/access" # only gitlab-runner's user should be able to read it
      group = "big" # every [[runners]] section needs another one
      size = "runherd-linux-large"

    [[runners.autoscaler.policy]]
      idle_count = 0 # how many VMs wait for jobs, so that these start faster
      idle_time = "5m0s"

  [runners.cache]
    Type = "s3"
    Shared = true # with the other runners that use this cache

    [runners.cache.s3]
      ServerAddress = "169.254.1.1:7470" # inside the VMs, nobody else needs to reach it
      BucketName = "gitlab"
      BucketLocation = "local"
      AccessKey = "me"
      SecretKey = "s<3"
      Insecure = true # plain HTTP, which stays on the VM's machine
      PathStyle = true
`
	got := RunnerConfig(RunnerOptions{
		Group: "big", Size: "runherd-linux-large", Platform: api.Platform{OS: api.Linux, Arch: api.X64},
		AccessFile: "/etc/gitlab-runner/access",
		Cache:      &api.GitLabCacheResponse{ServerAddress: "169.254.1.1:7470", Bucket: "gitlab", Region: "local", AccessKey: "me", SecretKey: "s<3"},
	})
	if got != linux {
		t.Errorf("got:\n%s", got)
	}

	got = RunnerConfig(RunnerOptions{
		URL: "https://git.example.com", Group: `"w"`, Size: "s", Platform: api.Platform{OS: api.Windows, Arch: api.X64},
		AccessFile: `C:\GitLab-Runner\access`, MaxVMs: 3,
	})
	for _, want := range []string{
		"# 3 or more", "max_instances = 3 ", `url = "https://git.example.com"`, `group = "\"w\""`,
		`access_file = "C:\\GitLab-Runner\\access"`, `shell = "powershell"`, "FF_USE_POWERSHELL_PATH_RESOLVER=1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "cache") || strings.Contains(got, "image:") {
		t.Errorf("too much:\n%s", got)
	}
}
