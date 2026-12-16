//go:build linux && amd64

package dedup

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	sysRenameat2        = 316 // __NR_renameat2 on linux/amd64
	renameNoReplaceFlag = 0x1 // RENAME_NOREPLACE
)

// platformRenameNoReplace performs renameat2(RENAME_NOREPLACE), which fails
// with EEXIST instead of replacing an existing destination.
func platformRenameNoReplace(oldpath, newpath string) error {
	oldp, err := syscall.BytePtrFromString(oldpath)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	newp, err := syscall.BytePtrFromString(newpath)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	atFdcwd := -100 // AT_FDCWD
	for {
		_, _, errno := syscall.Syscall6(sysRenameat2,
			uintptr(atFdcwd), uintptr(unsafe.Pointer(oldp)),
			uintptr(atFdcwd), uintptr(unsafe.Pointer(newp)),
			renameNoReplaceFlag, 0)
		runtime.KeepAlive(oldp)
		runtime.KeepAlive(newp)
		switch errno {
		case 0:
			return nil
		case syscall.EINTR:
			continue
		case syscall.ENOSYS, syscall.EINVAL, syscall.EOPNOTSUPP:
			return errRenameNoReplaceUnsupported
		default:
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errno}
		}
	}
}
