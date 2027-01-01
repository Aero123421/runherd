package store

import (
	"context"
	"fmt"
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

// Keep the predicates and expression indexes identical on both engines.
func (s *Store) jobScopeExpressions() (string, string) {
	expr := `json_extract(doc, '$.TargetID')`
	if s.postgres {
		// Match the encoded field directly, as in the OIDC indexes. A
		// jsonb cast rejects a NUL escape in an unrelated field.
		expr = `substring(doc FROM '"TargetID":"(([^"\\]|\\.)*)"')`
	}
	acctExpr := "CASE WHEN instr(repo, '/') > 0 THEN LOWER(substr(repo, 1, instr(repo, '/') - 1)) ELSE LOWER(repo) END"
	if s.postgres {
		acctExpr = "LOWER(split_part(repo, '/', 1))"
	}
	return expr, acctExpr
}

// jobFilterWhere builds the SQL WHERE clause for f, applying optional target
// filters (including legacy empty TargetIDs when requested) before LIMIT.
func (s *Store) jobFilterWhere(f JobFilter) (string, []any, error) {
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
	if f.Repo != "" { // GitHub does not care about the case of names either
		where, args = where+" AND LOWER(repo) = ?", append(args, strings.ToLower(f.Repo))
	}
	targetIDs := normalizeTerms(f.TargetIDs, false)
	if len(targetIDs) > 0 || f.IncludeEmptyTarget {
		expr, _ := s.jobScopeExpressions()
		var tconds []string
		if len(targetIDs) > 0 {
			tconds = append(tconds, expr+" IN ("+marks(len(targetIDs))+")")
			for _, id := range targetIDs {
				enc, err := s.encodeJSONTerm(id)
				if err != nil {
					return "", nil, err
				}
				args = append(args, enc)
			}
		}
		if f.IncludeEmptyTarget {
			tconds = append(tconds, "("+expr+" IS NULL OR "+expr+" = '')")
		}
		where += " AND (" + strings.Join(tconds, " OR ") + ")"
	}
	return where, args, nil
}

// EnsureJobIndexes prepares scoped history lookups on the leader, including
// jobs written before the current server version or after a downgrade.
func (s *Store) EnsureJobIndexes(ctx context.Context) error {
	target, account := s.jobScopeExpressions()
	return s.tx(ctx, func(q querier) error {
		for _, stmt := range []string{
			"CREATE INDEX IF NOT EXISTS jobs_target ON jobs ((" + target + "), queued_at, request_id)",
			"CREATE INDEX IF NOT EXISTS jobs_account ON jobs ((" + account + "), queued_at, request_id)",
			"CREATE INDEX IF NOT EXISTS jobs_repo ON jobs (LOWER(repo), queued_at, request_id)",
		} {
			if _, err := q.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("prepare job indexes: %w", err)
			}
		}
		return nil
	})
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

	where, args, err := s.jobFilterWhere(f)
	if err != nil {
		return nil, err
	}

	expr, acctExpr := s.jobScopeExpressions()
	var conds []string
	if len(targets) > 0 {
		conds = append(conds, expr+" IN ("+marks(len(targets))+")")
		for _, id := range targets {
			enc, err := s.encodeJSONTerm(id)
			if err != nil {
				return nil, err
			}
			args = append(args, enc)
		}
	}
	if len(normRepos) > 0 {
		conds = append(conds, "LOWER(repo) IN ("+marks(len(normRepos))+")")
		for _, r := range normRepos {
			args = append(args, r)
		}
	}
	if len(normAccounts) > 0 {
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
