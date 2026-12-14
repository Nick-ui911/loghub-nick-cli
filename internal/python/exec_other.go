//go:build !unix

package python

import "errors"

// shortcut: no exec(2) outside unix; loghub run only targets Linux containers.
func sysExec(string, []string, []string) error {
	return errors.New("replacing the process is only supported on unix")
}
