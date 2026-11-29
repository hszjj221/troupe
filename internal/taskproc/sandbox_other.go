//go:build !darwin

package taskproc

import "context"

const sandboxBinary = ""

func sandboxProfile(context.Context, []string) (string, error) {
	return "", ErrIsolationUnavailable
}
