package taskservice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestOnlyOneDaemonOwnsAStateDirectory(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS service")
	}
	root, err := os.MkdirTemp("/tmp", "troupe-service-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, Options{StateRoot: root}) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	timeout, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	for {
		client, err := Dial(timeout, filepath.Join(root, "control.sock"))
		if err == nil {
			client.Close()
			break
		}
		if timeout.Err() != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := Serve(timeout, Options{StateRoot: root}); !errors.Is(err, ErrDaemonRunning) {
		t.Fatalf("second serve: %v", err)
	}
	client, err := Dial(timeout, filepath.Join(root, "control.sock"))
	if err != nil {
		t.Fatalf("second server removed live socket: %v", err)
	}
	client.Close()
}
