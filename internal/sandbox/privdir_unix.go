//go:build unix

package sandbox

import (
	"fmt"
	"os"
	"syscall"
)

func checkPrivateDirOwner(dir string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fmt.Errorf("private directory %s ownership could not be verified", dir)
	}
	if want := uint32(os.Geteuid()); st.Uid != want {
		return fmt.Errorf("private directory %s is owned by uid %d, want %d", dir, st.Uid, want)
	}
	return nil
}
