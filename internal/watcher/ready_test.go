package watcher

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchPathsReady_CallsOnReadyOnceBeforeChangesAreSeen(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "hosts.yaml")
	ready := make(chan struct{}, 2)
	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- WatchPathsReady(ctx, func() []string { return []string{path} },
			func() { changed <- struct{}{} },
			func() { ready <- struct{}{} })
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("onReady was not called")
	}

	// Act: a change made after onReady must be seen.
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Assert
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("change after onReady was not seen")
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("WatchPathsReady returned %v", err)
	}
	if len(ready) != 0 {
		t.Error("onReady called more than once")
	}
}

func TestWatchPathsReady_SetupFailureSkipsOnReady(t *testing.T) {
	// Arrange: a missing parent directory fails the initial registration.
	missing := filepath.Join(t.TempDir(), "absent", "hosts.yaml")
	called := false

	// Act
	err := WatchPathsReady(context.Background(), func() []string { return []string{missing} },
		func() {}, func() { called = true })

	// Assert
	if err == nil || called {
		t.Fatalf("err = %v, onReady called = %v; want error and no onReady", err, called)
	}
}
