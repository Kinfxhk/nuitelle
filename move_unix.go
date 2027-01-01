//go:build darwin || linux

package main

import "golang.org/x/sys/unix"

func moveNoReplace(src, dst string) error {
	return moveWithFallback(src, dst, renameExclusive)
}

func moveWithFallback(src, dst string, rename func(string, string) error) error {
	err := rename(src, dst)
	// Older kernels and some network volumes reject the exclusive flag.
	// Preserve conflicts, permission errors and EXDEV for the caller.
	if err == unix.ENOSYS || err == unix.EINVAL || err == unix.ENOTSUP || err == unix.EOPNOTSUPP {
		return moveByLink(src, dst)
	}
	return err
}
