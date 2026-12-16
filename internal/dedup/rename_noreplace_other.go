//go:build !linux || !amd64

package dedup

// platformRenameNoReplace has no atomic no-replace syscall wrapper on this
// platform; the caller falls back to linkThenRemove.
func platformRenameNoReplace(oldpath, newpath string) error {
	return errRenameNoReplaceUnsupported
}
