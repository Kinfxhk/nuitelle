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
		// Do not leave an extra trash entry or block a restore retry.
		// A network error can also mean the unlink succeeded but its
		// acknowledgement was lost. Never roll back the sole surviving name.
		source, srcErr := os.Lstat(src)
		linked, dstErr := os.Lstat(dst)
		if srcErr == nil && dstErr == nil && os.SameFile(info, source) && os.SameFile(info, linked) {
			_ = os.Remove(dst)
		}
		return err
	}
	return nil
}
