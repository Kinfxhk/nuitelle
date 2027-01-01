//go:build !windows

package main

import "os"

// Link creates dst exclusively and preserves the file identity used by
// interrupted restores. A check followed by os.Rename could overwrite a
// concurrent writer. Fail closed if the volume cannot make hard links.
func moveByLink(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if err := os.Link(src, dst); err != nil {
		return err
	}
	if err := os.Remove(src); err != nil {
		return resolveUnlinkError(src, dst, info, err)
	}
	return nil
}

func resolveUnlinkError(src, dst string, original os.FileInfo, unlinkErr error) error {
	source, srcErr := os.Lstat(src)
	linked, dstErr := os.Lstat(dst)
	if dstErr != nil || !os.SameFile(original, linked) {
		return unlinkErr
	}
	// A network share may have completed the unlink but lost the reply.
	if os.IsNotExist(srcErr) || (srcErr == nil && !os.SameFile(original, source)) {
		return nil
	}
	if srcErr == nil {
		_ = os.Remove(dst) // Both names still refer to the original.
	}
	return unlinkErr
}
