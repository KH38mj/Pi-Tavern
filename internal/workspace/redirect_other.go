//go:build !windows

package workspace

import "os"

func redirectedEntry(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }
