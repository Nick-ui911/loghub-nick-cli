//go:build !unix

package cli

import "errors"

func execProcess(string, []string, []string) error {
	return errors.New("loghub run python is only supported on Linux")
}
