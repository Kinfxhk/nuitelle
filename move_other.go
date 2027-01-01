//go:build !darwin && !linux && !windows

package main

func moveNoReplace(src, dst string) error {
	return moveByLink(src, dst)
}
