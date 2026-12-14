package tenant

import "testing"

func TestTryAcquireUseDoesNotWaitBehindDeletion(t *testing.T) {
	registry := NewRegistry(t.TempDir())
	exclusive, err := registry.AcquireExclusiveUse("team-1")
	if err != nil {
		t.Fatal(err)
	}
	shared, acquired, err := registry.TryAcquireUse("team-1")
	if err != nil || acquired || shared != nil {
		t.Fatal("shared tenant lock was acquired while deletion held the exclusive lock")
	}
	if err := exclusive.Close(); err != nil {
		t.Fatal(err)
	}
	shared, acquired, err = registry.TryAcquireUse("team-1")
	if err != nil || !acquired || shared == nil {
		t.Fatal("shared tenant lock was unavailable after deletion released the exclusive lock")
	}
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
}
