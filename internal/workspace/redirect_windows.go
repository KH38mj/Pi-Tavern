package workspace

import (
	"os"
	"syscall"
)

// os.ModeSymlink does not cover all Windows directory reparse points.
func redirectedEntry(info os.FileInfo) bool {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attrs.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
