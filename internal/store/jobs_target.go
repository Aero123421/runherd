package store

import (
	"context"
	"encoding/json"
	"strings"
)

func normalizeTerms(in []string, lower bool) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if lower {
			s = strings.ToLower(s)
		}
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// JobsFor returns jobs matching f that belong to any of targetIDs, repos
// (exact case-insensitive owner/name match), or accounts (case-insensitive
// account prefix match, matching auth.Identity.Sees). Filtering, ordering, and
// LIMIT are applied in SQL without depending on existing scale_sets rows, so
// history for deleted scale sets remains visible and matches detail lookups.
func (s *Store) JobsFor(ctx context.Context, f JobFilter, targetIDs, repos, accounts []string) ([]*Job, error) {
	targets := normalizeTerms(targetIDs, false)
	normRepos := normalizeTerms(repos, true)
	normAccounts := normalizeTerms(accounts, true)
	if len(targets) == 0 && len(normRepos) == 0 && len(normAccounts) == 0 {
		return nil, nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}

	where, args := "WHERE 1 = 1", []any{}
	if len(f.States) > 0 {
		where += " AND state IN (" + marks(len(f.States)) + ")"
		for _, st := range f.States {
			args = append(args, string(st))
		}
	}
	if f.ScaleSetID != "" {
		where, args = where+" AND scale_set_id = ?", append(args, f.ScaleSetID)
	}
	if f.Repo != "" {
		where, args = where+" AND LOWER(repo) = ?", append(args, strings.ToLower(f.Repo))
	}

	var conds []string
	if len(targets) > 0 {
		expr := `json_extract(doc, '$.TargetID')`
		if s.postgres {
			// Match the encoded field directly, as in the OIDC indexes. A
			// jsonb cast rejects a NUL escape in an unrelated field.
			expr = `substring(doc FROM '"TargetID":"(([^"\\]|\\.)*)"')`
		}
		conds = append(conds, expr+" IN ("+marks(len(targets))+")")
		for _, id := range targets {
			if s.postgres {
				encoded, err := json.Marshal(id)
				if err != nil {
					return nil, err
				}
				id = string(encoded[1 : len(encoded)-1])
			}
			args = append(args, id)
		}
	}
	if len(normRepos) > 0 {
		conds = append(conds, "LOWER(repo) IN ("+marks(len(normRepos))+")")
		for _, r := range normRepos {
			args = append(args, r)
		}
	}
	if len(normAccounts) > 0 {
		acctExpr := "CASE WHEN instr(repo, '/') > 0 THEN LOWER(substr(repo, 1, instr(repo, '/') - 1)) ELSE LOWER(repo) END"
		if s.postgres {
			acctExpr = "LOWER(split_part(repo, '/', 1))"
		}
		conds = append(conds, acctExpr+" IN ("+marks(len(normAccounts))+")")
		for _, a := range normAccounts {
			args = append(args, a)
		}
	}
	where += " AND (" + strings.Join(conds, " OR ") + ")"
	order := " ORDER BY queued_at DESC, request_id DESC LIMIT ?"
	if f.Oldest {
		order = " ORDER BY queued_at, request_id LIMIT ?"
	}
	return jobs.list(ctx, s, s.db, where+order, append(args, limit)...)
}
