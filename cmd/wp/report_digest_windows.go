//go:build windows

package main

func localDiskSpace(string) (freeBytes, totalBytes uint64, ok bool) {
	return 0, 0, false
}
