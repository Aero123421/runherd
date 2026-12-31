// Package auth knows who is calling and what they may do.
package auth

import (
	"context"
	"slices"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
)

// Identity is a person or a program.
type Identity struct {
	Name string // as in the audit log: an e-mail address, "token:deploy", "local:root"
	Role api.Role
	// Targets limits what is visible and what may be changed, by target name. An
	// account stands for all of its repositories. Empty means everything.
	Targets []string
}

// Can reports whether the role is enough for something that affects all targets.
func (i Identity) Can(role api.Role) bool { return i.Role.Allows(role) && len(i.Targets) == 0 }

// CanFor is Can for something that belongs to one target.
func (i Identity) CanFor(role api.Role, target string) bool {
	return i.Role.Allows(role) && i.Sees(target)
}

// Sees reports whether something of this target or repository may be shown.
func (i Identity) Sees(target string) bool {
	account, _, _ := strings.Cut(target, "/")
	return len(i.Targets) == 0 || slices.ContainsFunc(i.Targets, func(t string) bool {
		return strings.EqualFold(t, target) || strings.EqualFold(t, account)
	})
}

type key struct{}

// With attaches an identity to a request that was authenticated.
func With(ctx context.Context, i Identity) context.Context { return context.WithValue(ctx, key{}, i) }

// From returns the identity of a request.
func From(ctx context.Context) (Identity, bool) {
	i, ok := ctx.Value(key{}).(Identity)
	return i, ok
}
