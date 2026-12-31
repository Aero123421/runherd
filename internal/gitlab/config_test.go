package gitlab

import (
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestRunnerConfig(t *testing.T) {
	const linux = `# For gitlab-runner's config.toml. Also set "concurrent" at the top of that file to
# 10 or more: it is how many jobs all runners in it may run together.
[[runners]]
  name = "big"
  url = "https://gitlab.com"
  token = "glrt-..." # GitLab shows it when you create the runner there
  request_concurrency = 4 # ask for several jobs at a time
  executor = "docker-autoscaler" # jobs run in containers; "instance" runs them in the VM itself
  # With "instance", jobs can only save a cache when these are set:
  # builds_dir = "/home/runner/builds"
  # cache_dir = "/home/runner/cache"

  [runners.docker]
    image = "ubuntu:24.04" # for jobs that name none
    privileged = true # for Docker in Docker; the VM keeps the job apart from everything else

  [runners.autoscaler]
    plugin = "fleeting-plugin-runherd" # must be in the PATH of gitlab-runner
    capacity_per_instance = 1 # every job gets a VM of its own ...
    max_use_count = 1         # ... that nothing ran in before
    max_instances = 10 # no more than gitlab.max_vms in Runherd's configuration
    update_interval_when_expecting = "250ms" # how soon a VM that has started is used

    [runners.autoscaler.plugin_config]
      access = "rht1.abc"
      group = "big" # every [[runners]] section needs another one
      size = "runherd-linux-large"

    [[runners.autoscaler.policy]]
      idle_count = 0 # how many VMs wait for jobs, so that these start faster
      idle_time = "5m0s"

  [runners.cache]
    Type = "s3"
    Path = "gitlab.com" # projects of another GitLab may have the same numbers
    Shared = true # with the other runners that use this cache

    [runners.cache.s3]
      ServerAddress = "cache.runherd.internal:7470" # inside the VMs, nobody else needs to reach it
      BucketName = "runherd"
      BucketLocation = "us-east-1"
      AccessKey = "me"
      SecretKey = "s<3"
      Insecure = true # plain HTTP, which stays on the VM's machine
      PathStyle = true
`
	got := RunnerConfig(RunnerOptions{
		URL: "https://gitlab.com", Group: "big", Size: "runherd-linux-large", Platform: api.Platform{OS: api.Linux, Arch: api.X64},
		Access: "rht1.abc", MaxVMs: 10,
		Cache: &api.GitLabCacheResponse{ServerAddress: "cache.runherd.internal:7470", Bucket: "runherd", Region: "us-east-1", AccessKey: "me", SecretKey: "s<3"},
	})
	if got != linux {
		t.Errorf("got:\n%s", got)
	}

	for url, want := range map[string]string{
		"https://gitlab.example.com/": "gitlab.example.com", "http://10.1.2.3:8080": "10.1.2.3:8080", "https://example.com/gitlab/": "example.com/gitlab",
	} {
		if got := (RunnerOptions{URL: url}).Place(); got != want {
			t.Errorf("the cache of %s is at %q, want %q", url, got, want)
		}
	}

	got = RunnerConfig(RunnerOptions{
		URL: "https://git.example.com", Group: `"w"`, Size: "s", Platform: api.Platform{OS: api.Windows, Arch: api.X64}, Access: "rht1.abc", MaxVMs: 3,
	})
	for _, want := range []string{
		"# 3 or more", "max_instances = 3 ", `url = "https://git.example.com"`, `group = "\"w\""`,
		`executor = "instance"`, `shell = "powershell"`, "FF_USE_POWERSHELL_PATH_RESOLVER=1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "cache") || strings.Contains(got, "docker") {
		t.Errorf("too much:\n%s", got)
	}

	got = RunnerConfig(RunnerOptions{URL: "https://gitlab.com", Group: "mac", Size: "s", Platform: api.Platform{OS: api.MacOS, Arch: api.ARM64}})
	for _, want := range []string{`executor = "instance"`, `builds_dir = "/`, `cache_dir = "/`} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in:\n%s", want, got)
		}
	}
}
