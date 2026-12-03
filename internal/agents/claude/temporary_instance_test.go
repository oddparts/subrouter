package claude

import (
	"sync"
	"testing"
)

func TestConcurrentTemporaryInstancesHaveIndependentDirectories(t *testing.T) {
	store := Store{Dir: t.TempDir()}
	const count = 24
	paths := make(chan string, count)
	failures := make(chan error, count)
	var workers sync.WaitGroup
	for range count {
		workers.Add(1)
		go func() {
			defer workers.Done()
			path, _, err := store.CreateTempInstance()
			if err != nil {
				failures <- err
				return
			}
			paths <- path
		}()
	}
	workers.Wait()
	close(paths)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for path := range paths {
		if seen[path] {
			t.Fatalf("login operations share %s", path)
		}
		seen[path] = true
	}
	if len(seen) != count {
		t.Fatalf("instances=%d, want%d", len(seen), count)
	}
}
