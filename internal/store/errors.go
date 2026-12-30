package store

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

// isUnique recognizes a violated UNIQUE or PRIMARY KEY constraint.
func isUnique(err error) bool {
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		return e.Code == "23505"
	}
	if e, ok := errors.AsType[*sqlite.Error](err); ok {
		const constraintPrimaryKey, constraintUnique = 1555, 2067
		return e.Code() == constraintPrimaryKey || e.Code() == constraintUnique
	}
	return false
}
