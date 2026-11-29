package taskproc

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const sandboxBinary = "/usr/bin/sandbox-exec"

func sandboxProfile(ctx context.Context, roots []string) (string, error) {
	var profile strings.Builder
	profile.WriteString("(version 1)\n(allow default)\n(deny file-write*)\n(allow file-write-data (literal \"/dev/null\"))\n")
	// Every descendant must stay under the supervisor's owning group,
	// including programs using posix_spawn to create their own group.
	fmt.Fprintf(&profile, "(deny syscall-unix (syscall-number %d) (syscall-number %d))\n", syscall.SYS_SETSID, syscall.SYS_SETPGID)
	for _, root := range roots {
		fmt.Fprintf(&profile, "(allow file-write* (subpath %s))\n", strconv.Quote(root))
	}
	out, err := exec.CommandContext(ctx, sandboxBinary, "-p", profile.String(), "/usr/bin/true").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: sandbox-exec: %v %s", ErrIsolationUnavailable, err, out)
	}
	return profile.String(), nil
}
