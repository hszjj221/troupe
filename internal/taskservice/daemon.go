package taskservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const socketName = "control.sock"

var ErrDaemonRunning = errors.New("another daemon already owns the state directory")

func StateRoot() (string, error) {
	dir := os.Getenv("TROUPE_STATE_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".troupe-v0")
	}
	return privateDirectory(dir)
}

func privateDirectory(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("state directory %s must be owned by the current user with permissions 0700", path)
	}
	return filepath.EvalSymlinks(path)
}

func acquire(root string) (*os.File, error) {
	path := filepath.Join(root, "daemon.lock")
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrDaemonRunning
		}
		return nil, err
	}
	return f, nil
}

func Connect(ctx context.Context, root string) (*Client, error) {
	if runtime.GOOS != "darwin" {
		return nil, errors.New("Troupe v0 requires macOS")
	}
	root, err := privateDirectory(root)
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(root, socketName)
	if len(socket) >= 104 {
		return nil, fmt.Errorf("Unix socket path is too long: use a shorter TROUPE_STATE_DIR for %s", socket)
	}
	if c, err := Dial(ctx, socket); err == nil {
		return c, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(root, "daemon.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd := exec.Command(path, "__daemon", root)
	cmd.Dir = root
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		c, err := Dial(wait, socket)
		if err == nil {
			return c, nil
		}
		select {
		case <-wait.Done():
			return nil, fmt.Errorf("daemon did not become ready (see %s): %w", logPath, err)
		case <-tick.C:
		}
	}
}
