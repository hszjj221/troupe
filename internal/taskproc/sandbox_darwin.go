package taskproc

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

const sandboxBinary = "/usr/bin/sandbox-exec"

func sandboxProfile(ctx context.Context, roots []string) (string, error) {
	var profile strings.Builder
	profile.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n(allow file-write-data (literal \"/dev/null\"))\n")
	for _, root := range roots {
		fmt.Fprintf(&profile, "(allow file-write* (subpath %s))\n", strconv.Quote(root))
	}
	out, err := exec.CommandContext(ctx, sandboxBinary, "-p", profile.String(), "/usr/bin/true").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: sandbox-exec: %v %s", ErrIsolationUnavailable, err, out)
	}
	return profile.String(), nil
}
