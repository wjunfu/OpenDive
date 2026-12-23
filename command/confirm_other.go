//go:build !windows

package command

// confirmShellDefault fails closed when no interactive confirmation hook is provided.
func confirmShellDefault(script, reason string) bool {
	return false
}
