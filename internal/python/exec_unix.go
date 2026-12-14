//go:build unix

package python

import "syscall"

// sysExec replaces the process, so signals go straight to the app and its exit status is ours.
var sysExec = syscall.Exec
