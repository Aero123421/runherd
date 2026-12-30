package store

import (
	"context"
	"time"
)

const schemaApps = `
CREATE TABLE apps (id TEXT PRIMARY KEY, doc TEXT NOT NULL, name TEXT NOT NULL UNIQUE);
`

// App is a GitHub App that was connected at run time instead of in the
// configuration file.
type App struct {
	ID         string
	Name       string
	URL        string
	ClientID   string
	AppID      int64
	Slug       string
	InstallURL string
	KeySealed  []byte
	CreatedBy  string
	CreatedAt  time.Time
	// Removed is set when an administrator disconnects the App. The record goes
	// once nothing is left at GitHub that needs its key.
	Removed time.Time
}

var apps = table[App]{"apps", func(v *App) string { return v.ID }, []string{"name"}, func(v *App) []any { return []any{v.Name} }}

func (s *Store) Apps(ctx context.Context) ([]*App, error) {
	return apps.list(ctx, s, s.db, "ORDER BY name")
}
func (s *Store) PutApp(ctx context.Context, a *App) error { return apps.put(ctx, s, s.db, a) }
func (s *Store) DeleteApp(ctx context.Context, id string) error {
	n, err := apps.delete(ctx, s, s.db, "id = ?", id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
