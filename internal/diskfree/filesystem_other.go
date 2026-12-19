//go:build !windows

package diskfree

// FileSystem is not read off Windows: other systems keep their handling of
// files too large for the disk's format, which is to fail the write.
func FileSystem(path string) string { return "" }
