//go:build !linux

package guest

// growDisk has nothing to do: elsewhere the image takes care of its disk.
func growDisk() error { return nil }
