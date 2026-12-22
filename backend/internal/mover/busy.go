package mover

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// ErrBusy means another program is using the file. The caller should leave
// it alone and try again later.
var ErrBusy = errors.New("file is in use by another program")

// OpenSource opens a file for reading and, while it is open, stops other
// programs from writing to it. It returns ErrBusy if one already has it open
// for writing or, when the source is to be deleted, in any way that would
// prevent that.
func OpenSource(path string, toDelete bool) (*os.File, error) {
	access := uint32(windows.GENERIC_READ)
	if toDelete {
		access |= windows.DELETE
	}
	return open(path, access)
}

// Busy reports whether OpenSource would return ErrBusy. For a file that is to
// be deleted or moved it doesn't ask to read it, because then antivirus
// software scans the file first, which takes far longer than renaming it.
func Busy(path string, toDelete bool) bool {
	access := uint32(windows.GENERIC_READ)
	if toDelete {
		access = windows.DELETE
	}
	f, err := open(path, access)
	if err == nil {
		f.Close()
	}
	return errors.Is(err, ErrBusy)
}

func open(path string, access uint32) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if isSharingError(err) {
			return nil, ErrBusy
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// busyOr returns ErrBusy if err was caused by a file in use, otherwise err.
// Windows reports replacing an open destination as "access denied".
func busyOr(err error, dst string) error {
	if isSharingError(err) || Busy(dst, true) {
		return ErrBusy
	}
	return err
}

func isSharingError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
