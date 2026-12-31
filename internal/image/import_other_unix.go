//go:build unix && !linux && !darwin

package image

func renameNoReplace(from, to string) (viaLink bool, err error) {
	return true, linkNoReplace(from, to)
}
