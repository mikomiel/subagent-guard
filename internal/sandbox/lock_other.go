//go:build !unix

package sandbox

import (
	"errors"
	"os"
)

func flockTryExclusive(*os.File) error {
	return errors.ErrUnsupported
}

func flockShared(*os.File) error {
	return errors.ErrUnsupported
}

func flockUnlock(*os.File) error {
	return errors.ErrUnsupported
}
