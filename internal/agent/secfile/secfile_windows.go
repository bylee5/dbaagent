//go:build windows

package secfile

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sddl grants full access to SYSTEM (SY), the Administrators group (BA) and the object's owner
// (OW, Owner Rights: the account that created it, SYSTEM when the agent runs as a service); P
// protects the DACL from inherited entries (the ProgramData default lets Users read).
const sddl = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)"

func descriptor() (*windows.SECURITY_DESCRIPTOR, error) {
	return windows.SecurityDescriptorFromString(sddl)
}

// MkdirAll creates dir (and parents) and gives dir the private DACL.
func MkdirAll(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return protect(dir)
}

// create makes a new file that has the private DACL from the start, so no other user can open it
// between its creation and the first write.
func create(path string) (*os.File, error) {
	sd, err := descriptor()
	if err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	h, err := windows.CreateFile(p, windows.GENERIC_WRITE, 0, sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "create", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// protect sets the private DACL on an existing file or directory.
func protect(path string) error {
	sd, err := descriptor()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// Private reports whether path's DACL grants access to nobody but SYSTEM, Administrators and
// the owner, and is protected from inheritance.
func Private(path string) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	s := sd.String()
	i := strings.Index(s, "D:")
	if i < 0 {
		return false, nil
	}
	d := s[i:]
	if !strings.HasPrefix(d, "D:P") {
		return false, nil
	}
	for _, ace := range strings.Split(strings.TrimPrefix(d, "D:P"), ")") {
		ace = strings.TrimPrefix(ace, "(")
		if ace == "" {
			continue
		}
		f := strings.Split(ace, ";")
		if len(f) < 6 || f[0] != "A" {
			continue // deny entries only take access away
		}
		if sid := f[5]; sid != "SY" && sid != "BA" && sid != "OW" && sid != "S-1-5-18" && sid != "S-1-5-32-544" && sid != "S-1-3-4" {
			return false, nil
		}
	}
	return true, nil
}
