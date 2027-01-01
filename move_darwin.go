package main

import "golang.org/x/sys/unix"

func moveNoReplace(src, dst string) error {
	return unix.RenamexNp(src, dst, unix.RENAME_EXCL)
}
