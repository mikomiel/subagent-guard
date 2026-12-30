//go:build !unix

package sandbox

import "os"

func checkPrivateDirOwner(string, os.FileInfo) error {
	return nil
}
