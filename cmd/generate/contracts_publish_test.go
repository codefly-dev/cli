package generate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestContractDescriptorRemainsReadableDuringPublication(t *testing.T) {
	root := t.TempDir()
	endpoint := filepath.Join("api", "grpc")
	live := filepath.Join(root, endpoint)
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(live, "contract.binpb")
	if err := os.WriteFile(filename, []byte("previous"), 0o644); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	stop, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		close(started)
		for stop.Err() == nil {
			b, err := os.ReadFile(filename)
			if err != nil {
				done <- err
				return
			}
			if string(b) != "previous" && string(b) != "next" {
				done <- fmt.Errorf("partial descriptor %q", b)
				return
			}
		}
		done <- nil
	}()
	<-started
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	for i := 0; i < 100; i++ {
		staging, err := os.MkdirTemp(root, ".generation-")
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(staging, endpoint)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "contract.binpb"), []byte("next"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := publishContractPaths(t.Context(), root, staging, []string{endpoint}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(staging); err != nil {
			t.Fatal(err)
		}
	}
}

func TestContractPublicationRestoresEarlierEndpointsWhenLaterPromotionFails(t *testing.T) {
	root, staged := t.TempDir(), t.TempDir()
	for dir, value := range map[string]string{root: "old", staged: "new"} {
		if err := os.Mkdir(filepath.Join(dir, "endpoint"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "endpoint", "contract.binpb"), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := publishContractPaths(t.Context(), root, staged, []string{"endpoint", "absent"}); err == nil {
		t.Fatal("expected promotion to fail")
	}
	got, err := os.ReadFile(filepath.Join(root, "endpoint", "contract.binpb"))
	if err != nil || string(got) != "old" {
		t.Fatalf("old endpoint lost: %q, %v", got, err)
	}
}
