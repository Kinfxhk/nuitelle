//go:build !darwin && !linux && !windows

package main

import "os"

// Never fall back to a replacing rename on platforms without exclusive rename.
func moveNoReplace(src, dst string) error {
	if err := os.Link(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}
