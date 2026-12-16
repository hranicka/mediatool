package dedup

import (
	"errors"
	"fmt"
	"os"
)

var (
	errTargetExists               = errors.New("target already exists")
	errRenameNoReplaceUnsupported = errors.New("RENAME_NOREPLACE unsupported")
)

// renameNoReplace renames oldpath to newpath without ever replacing an
// existing newpath. The no-replace guarantee is enforced atomically by the
// kernel, closing the check-then-rename race; when the platform cannot do
// an atomic no-replace rename it falls back to linking then unlinking.
func renameNoReplace(oldpath, newpath string) error {
	err := platformRenameNoReplace(oldpath, newpath)
	if errors.Is(err, errRenameNoReplaceUnsupported) {
		err = linkThenRemove(oldpath, newpath)
	}
	if err == nil {
		return nil
	}
	if os.IsExist(err) {
		return fmt.Errorf("%w: %s", errTargetExists, newpath)
	}
	return err
}

// linkThenRemove atomically claims newpath by hard-linking oldpath to it
// (link fails with EEXIST if newpath already exists) and then removing the
// old directory entry. Both names live in the same directory, hence the
// same filesystem.
func linkThenRemove(oldpath, newpath string) error {
	if err := os.Link(oldpath, newpath); err != nil {
		return err
	}
	if err := os.Remove(oldpath); err != nil {
		if cleanupErr := os.Remove(newpath); cleanupErr != nil {
			return fmt.Errorf("unlink %s: %v (cleanup %s: %v)", oldpath, err, newpath, cleanupErr)
		}
		return err
	}
	return nil
}
