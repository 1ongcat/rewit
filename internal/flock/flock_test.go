package flock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWithLock_ConcurrentAppends(t *testing.T) {
	dir := t.TempDir()
	dataPath := filepath.Join(dir, "events.jsonl")
	lockPath := dataPath + ".lock"

	const workers = 8
	const perWorker = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				err := WithLock(lockPath, func() error {
					f, err := os.OpenFile(dataPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
					if err != nil {
						return err
					}
					defer f.Close()
					_, err = fmt.Fprintf(f, "{\"worker\":%d,\"seq\":%d}\n", id, i)
					return err
				})
				if err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent lock error: %v", err)
	}

	var count int
	if err := WithRLock(lockPath, func() error {
		b, err := os.ReadFile(dataPath)
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		count = len(lines)
		return nil
	}); err != nil {
		t.Fatalf("WithRLock failed: %v", err)
	}
	if count != workers*perWorker {
		t.Fatalf("expected %d lines, got %d", workers*perWorker, count)
	}
}

func TestOFDLock_TimeoutAndIndependentFDClose(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "ofd.lock")

	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- WithLock(lockPath, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	// Closing an unrelated fd to the same lock file in the same process must NOT
	// release the OFD lock (unlike legacy POSIX fcntl(F_SETLK)).
	unrelated, err := os.OpenFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("open unrelated fd: %v", err)
	}
	_ = unrelated.Close()

	// Non-blocking TryWithLock must report busy.
	acquired, err := TryWithLock(lockPath, func() error { return nil })
	if err != nil {
		t.Fatalf("TryWithLock error: %v", err)
	}
	if acquired {
		t.Fatal("expected TryWithLock to fail while OFD lock is held (even after unrelated fd close)")
	}

	// Timed lock must return ErrLockTimeout.
	err = WithLockTimeout(lockPath, 30*time.Millisecond, func() error { return nil })
	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("expected ErrLockTimeout, got %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("holder WithLock failed: %v", err)
	}

	// After release, acquisition succeeds immediately.
	acquired, err = TryWithLock(lockPath, func() error { return nil })
	if err != nil || !acquired {
		t.Fatalf("expected TryWithLock to succeed after release: acquired=%v err=%v", acquired, err)
	}
}
