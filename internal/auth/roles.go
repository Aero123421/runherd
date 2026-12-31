package auth

import (
	"slices"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// roleOrder is from the least to the most.
var roleOrder = []api.Role{"", api.RoleGitLab, api.RoleViewer, api.RoleOperator, api.RoleAdmin}

// assign finds the role of a person. The highest matching one wins; when several
// rules give it, their targets add up. ok is false when no rule matches.
func assign(rules []config.RoleRule, email string, groups []string) (role api.Role, targets []string, ok bool) {
	everything := false
	for _, r := range rules {
		matches := email != "" && slices.ContainsFunc(r.Users, func(u string) bool { return sameEmail(u, email) }) ||
			slices.ContainsFunc(r.Groups, func(g string) bool { return slices.Contains(groups, g) })
		if !matches || slices.Index(roleOrder, r.Role) < slices.Index(roleOrder, role) {
			continue
		}
		if r.Role != role {
			role, targets, everything = r.Role, nil, false
		}
		everything = everything || len(r.Targets) == 0
		targets = append(targets, r.Targets...)
	}
	if everything {
		targets = nil
	}
	return role, targets, role != ""
}

// sameEmail ignores case. EqualFold also takes letters for the same that only
// look alike, such as the long s, but those have more bytes.
func sameEmail(a, b string) bool { return len(a) == len(b) && strings.EqualFold(a, b) }
