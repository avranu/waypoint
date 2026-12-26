//go:build windows

package main

func localDiskSpace(string) (freeBytes, totalBytes uint64, fsID string, ok bool) {
	return 0, 0, "", false
}

func lockDigestState(string) (func(), error) {
	return func() {}, nil
}
