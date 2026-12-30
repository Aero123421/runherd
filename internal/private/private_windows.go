package private

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// admins are the rights that all directories get. They inherit nothing from above,
// because everybody can read below ProgramData and write to a new directory on another
// disk. SYSTEM and administrators may do anything, also with everything below.
const admins = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// also gives somebody the same rights: a SID, or OW for whoever a file belongs to.
func also(who string) string { return "(A;OICI;FA;;;" + who + ")" }

// Dir makes a directory for the current user, the system and administrators only,
// unless it exists. Those above it that are missing as well become the same: whoever
// may use a directory gets there without rights to the ones above.
func Dir(path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if above := filepath.Dir(path); above != path {
		if err := Dir(above); err != nil {
			return err
		}
	}
	if err := mkdir(path, admins+also("OW")); !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// Own is like Dir, but for a directory that nobody else has anything to do with. One
// that exists and inherits its rights gets those of a new one.
func Own(path string) error {
	if err := Dir(path); err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if closed, err := protected(sd); closed || err != nil {
		return err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	return protect(path, admins+also(me.User.Sid.String())) // it may belong to somebody else
}

// Admins makes a directory that belongs to administrators and that nobody else can
// use, or turns one that exists into that. Everybody may make files and directories
// below ProgramData, so it fails when others have put something there before.
func Admins(path string) error {
	if err := mkdir(path, "O:BA"+admins); !errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, err := claim(path); err != nil {
		return err
	}
	if err := protect(path, admins); err != nil {
		return err
	}
	return filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		closed, err := claim(p)
		if err == nil && closed && d.IsDir() && p != path {
			return filepath.SkipDir // others could not put anything into it
		}
		return err
	})
}

// claim gives a file or directory of the current user to administrators, so that a
// program without their rights cannot change it any more. closed says that it inherits
// nothing. It fails if it belongs to somebody else.
func claim(path string) (closed bool, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	// If it is a link, it matters whose link it is.
	h, err := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_OWNER, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	of, _, err := sd.Owner()
	if err != nil {
		return false, err
	}
	me, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, err
	}
	switch {
	case of.IsWellKnown(windows.WinLocalSystemSid), of.IsWellKnown(windows.WinBuiltinAdministratorsSid):
	case of.Equals(me.User.Sid):
		sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return false, err
		}
		if err := windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, sid, nil, nil, nil); err != nil {
			return false, &os.PathError{Op: "take over", Path: path, Err: err}
		}
	default:
		who := of.String()
		if name, domain, _, err := of.LookupAccount(""); err == nil {
			who = domain + `\` + name
		}
		return false, fmt.Errorf("%s belongs to %s, who may have put anything there, and services with all rights would follow it: look at it; "+
			"then delete it, or run `icacls \"%s\" /setowner *S-1-5-32-544 /T` to keep it, and try again", path, who, path)
	}
	return protected(sd)
}

func protected(sd *windows.SECURITY_DESCRIPTOR) (bool, error) {
	control, _, err := sd.Control()
	return control&windows.SE_DACL_PROTECTED != 0, err
}

// protect replaces the rights to a directory, and what is below it inherits them.
func protect(path, rights string) error {
	sd, err := windows.SecurityDescriptorFromString(rights)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if err != nil {
		return &os.PathError{Op: "close to others", Path: path, Err: err}
	}
	return nil
}

func mkdir(path, rights string) error {
	sd, err := windows.SecurityDescriptorFromString(rights)
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	if err := windows.CreateDirectory(p, &sa); err != nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: err}
	}
	return nil
}

// replace renames a file. Windows refuses that for the moment in which another program
// has one of the two open, and virus scanners look at every new file.
func replace(from, to string) error {
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.Rename(from, to)
		if wait > time.Second || !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return err
		}
		time.Sleep(wait)
	}
}
