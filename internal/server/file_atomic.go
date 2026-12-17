package server

import (
	"os"
	"workbuddy2api/internal/settings"
)

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	return settings.WriteAtomic(path, data, mode, settings.DefaultFileOps())
}
func writeFileAtomicWith(path string, data []byte, mode os.FileMode, rename func(string, string) error) error {
	ops := settings.DefaultFileOps()
	ops.Rename = rename
	return settings.WriteAtomic(path, data, mode, ops)
}
