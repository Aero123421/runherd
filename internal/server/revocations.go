package server

import (
	"context"
	"fmt"

	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/store"
)

// applyRevokedAgents reapplies explicit agent removals from server.yaml's
// revoked_agents on normal leadership startup before listeners open or
// scheduling begins. It never matches display names or wildcards, skips IDs
// absent from the database, and fails closed on validation, audit, or removal
// errors.
func (s *Server) applyRevokedAgents(ctx context.Context) error {
	if err := s.cfg.ValidateRevokedAgents(); err != nil {
		return err
	}
	for _, agentID := range s.cfg.RevokedAgents {
		a := s.fleet.Agent(agentID)
		if a == nil {
			continue
		}
		vms := len(s.fleet.Instances(func(inst *store.Instance) bool { return inst.AgentID == a.ID }))
		if err := s.audit(ctx, auth.Identity{Name: "config:revoked_agents"}, "machine.remove", a.Name, map[string]any{
			"id": a.ID, "vms": vms, "source": "revoked_agents",
		}); err != nil {
			return fmt.Errorf("revoke agent %s: %w", a.ID, err)
		}
		if err := s.fleet.RemoveAgent(ctx, a.ID); err != nil {
			return fmt.Errorf("revoke agent %s: %w", a.ID, err)
		}
		s.log.Info("removed revoked agent", "machine", a.Name, "id", a.ID, "vms", vms)
	}
	return nil
}
