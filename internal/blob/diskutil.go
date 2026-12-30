package blob

import (
	"bytes"
	"errors"
)

// diskutilRotates reads what "diskutil info -plist" says about a disk. SolidState
// is missing for disks that do not tell, some with USB for example.
func diskutilRotates(plist []byte) (bool, error) {
	_, value, _ := bytes.Cut(plist, []byte("<key>SolidState</key>"))
	switch value = bytes.TrimSpace(value); {
	case bytes.HasPrefix(value, []byte("<true/>")):
		return false, nil
	case bytes.HasPrefix(value, []byte("<false/>")):
		return true, nil
	}
	return false, errors.New("the disk does not say")
}
