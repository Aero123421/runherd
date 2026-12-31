//go:build unix

package store

func syncPreparedFile(path string) error {
	return syncSnapshot(path)
}
