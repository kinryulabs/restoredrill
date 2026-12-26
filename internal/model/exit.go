package model

import "errors"

// ErrEngine means podman, docker or a helper container had trouble, which says nothing
// about the backup.
var ErrEngine = errors.New("the container engine had a problem")

// ExitCode returns the exit status of a command that ran inside a container and
// failed. ok is false when the command never ran, or the engine itself failed: that
// says nothing about the backup. 125 to 127 are the engine's own failures or a command
// that is not there.
func ExitCode(err error) (code int, ok bool) {
	var e interface{ ExitCode() int }
	if !errors.As(err, &e) {
		return 0, false
	}
	code = e.ExitCode()
	return code, code > 0 && (code < 125 || code > 127)
}
