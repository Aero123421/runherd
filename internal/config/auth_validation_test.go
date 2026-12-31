package config

import (
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestAuthValidation(t *testing.T) {
	base := func() Server {
		return Server{
			Auth: Auth{
				OIDC: &OIDC{
					Issuer:   "https://idp.example.com",
					ClientID: "runherd",
				},
				Roles: []RoleRule{
					{Role: api.RoleAdmin, Groups: []string{"admins"}},
				},
			},
		}
	}

	t.Run("defaults", func(t *testing.T) {
		c := base()
		if err := c.Finish(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if c.Auth.OIDC.RevalidateEvery.D() != 15*time.Minute {
			t.Fatalf("default revalidate_every = %v, want 15m", c.Auth.OIDC.RevalidateEvery.D())
		}
	})

	for name, tt := range map[string]struct {
		edit    func(*Server)
		wantErr string
	}{
		"valid trusted proxies": {func(c *Server) {
			p1, _ := ParseNetwork("127.0.0.1")
			p2, _ := ParseNetwork("10.0.0.0/8")
			c.Auth.TrustedProxies = []Network{p1, p2}
		}, ""},
		"invalid trusted proxy": {func(c *Server) {
			c.Auth.TrustedProxies = []Network{{}}
		}, "auth.trusted_proxies[0]"},
		"valid trusted jwks origin": {func(c *Server) {
			c.Auth.OIDC.TrustedJWKSOrigins = []string{"https://www.googleapis.com"}
		}, ""},
		"http trusted jwks origin": {func(c *Server) {
			c.Auth.OIDC.TrustedJWKSOrigins = []string{"http://keys.example.com"}
		}, "auth.oidc.trusted_jwks_origins[0]"},
		"path in trusted jwks origin": {func(c *Server) {
			c.Auth.OIDC.TrustedJWKSOrigins = []string{"https://keys.example.com/certs"}
		}, "auth.oidc.trusted_jwks_origins[0]"},
		"negative revalidate_every": {func(c *Server) {
			c.Auth.OIDC.RevalidateEvery = -1
		}, "auth.oidc.revalidate_every"},
		"overflow revalidate_every": {func(c *Server) {
			c.Auth.OIDC.RevalidateEvery = maxDuration + 1
		}, "auth.oidc.revalidate_every"},
		"empty group name": {func(c *Server) {
			c.Auth.Roles = []RoleRule{{Role: api.RoleAdmin, Groups: []string{""}}}
		}, "auth.roles[0].groups"},
		"whitespace group name": {func(c *Server) {
			c.Auth.Roles = []RoleRule{{Role: api.RoleAdmin, Groups: []string{"   "}}}
		}, "auth.roles[0].groups"},
	} {
		t.Run(name, func(t *testing.T) {
			c := base()
			tt.edit(&c)
			err := c.Finish()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}
