//go:build unix && !linux && !darwin

package store

func publishNoReplace(from, to string) error {
	return linkNoReplace(from, to)
}
