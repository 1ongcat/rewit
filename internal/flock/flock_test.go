package flock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
