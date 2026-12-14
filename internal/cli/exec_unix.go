//go:build unix

package cli

import "syscall"

var execProcess = syscall.Exec
