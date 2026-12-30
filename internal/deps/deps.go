//go:build tools

// Package deps pins modules that several packages share, so that go.mod stays
// stable while they are being written.
package deps

import (
	_ "github.com/actions/scaleset"
	_ "github.com/actions/scaleset/listener"
	_ "github.com/coreos/go-oidc/v3/oidc"
	_ "github.com/google/go-cmp/cmp"
	_ "github.com/hashicorp/go-hclog"
	_ "github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/kdomanski/iso9660"
	_ "github.com/miekg/dns"
	_ "github.com/prometheus/client_golang/prometheus"
	_ "github.com/prometheus/client_golang/prometheus/collectors"
	_ "github.com/prometheus/client_golang/prometheus/promhttp"
	_ "github.com/spf13/cobra"
	_ "github.com/vishvananda/netlink"
	_ "gitlab.com/gitlab-org/fleeting/fleeting/connector"
	_ "gitlab.com/gitlab-org/fleeting/fleeting/integration"
	_ "gitlab.com/gitlab-org/fleeting/fleeting/plugin"
	_ "gitlab.com/gitlab-org/fleeting/fleeting/provider"
	_ "go.yaml.in/yaml/v3"
	_ "golang.org/x/crypto/ssh"
	_ "golang.org/x/net/http2"
	_ "golang.org/x/oauth2"
	_ "golang.org/x/sync/errgroup"
	_ "golang.org/x/sync/singleflight"
	_ "golang.org/x/sys/unix"
	_ "golang.org/x/sys/windows"
	_ "golang.org/x/sys/windows/svc"
	_ "golang.org/x/sys/windows/svc/eventlog"
	_ "golang.org/x/sys/windows/svc/mgr"
	_ "golang.org/x/time/rate"
	_ "modernc.org/sqlite"
)
