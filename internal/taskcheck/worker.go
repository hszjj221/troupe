package taskcheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Worker runs inside the step sandbox. It resolves the selected Go packages
// before running tests so evidence cannot refer to the standard library or a
// dependency outside this checkout.
func Worker(argv []string) int {
	if len(argv) < 2 {
		return 2
	}
	goBin, args := argv[0], argv[1:]
	dir, err := os.Getwd()
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err == nil {
		err = inCheckout(goBin, dir, args)
	}
	if err != nil {
		_ = json.NewEncoder(os.Stdout).Encode(struct{ Action, Output string }{"scope_error", err.Error()})
		return 2
	}
	cmd := exec.Command(goBin, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	err = cmd.Run()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if code := exit.ExitCode(); code >= 0 {
			return code
		}
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func inCheckout(goBin, root string, testArgs []string) error {
	args := []string{"list", "-json"}
	for _, arg := range testArgs[1:] {
		if strings.HasPrefix(arg, "-tags=") || !strings.HasPrefix(arg, "-") {
			args = append(args, arg)
		}
	}
	cmd := exec.Command(goBin, args...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	decode := json.NewDecoder(stdout)
	var invalid error
	count := 0
	for {
		var pkg struct{ Dir, ImportPath string }
		err := decode.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			invalid = err
			break
		}
		count++
		dir, err := filepath.EvalSymlinks(pkg.Dir)
		if err != nil || (dir != root && !strings.HasPrefix(dir, root+string(filepath.Separator))) {
			invalid = fmt.Errorf("Go package %q is outside the checked-out revision", pkg.ImportPath)
		}
	}
	if invalid != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("resolve project Go packages: %w", err)
	}
	if invalid != nil {
		return invalid
	}
	if count == 0 {
		return errors.New("the selected Go package set is empty")
	}
	return nil
}
