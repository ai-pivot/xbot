package vectordb

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestSetLLMContentCompressor_ConcurrentRace(t *testing.T) {
	defer SetLLMContentCompressor(nil)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if j%2 == 0 {
					SetLLMContentCompressor(func(_ context.Context, content string, _ int) (string, error) {
						return content, nil
					})
				} else {
					SetLLMContentCompressor(nil)
				}
				_ = getLLMContentCompressor()
			}
		}(i)
	}
	wg.Wait()
}

func TestArchivalSearch_ConcurrentDeleteTolerance(t *testing.T) {
	embed := func(_ context.Context, text string) ([]float32, error) {
		return []float32{1, 0, 0, 0}, nil
	}
	svc, err := NewArchivalService(t.TempDir(), embed)
	if err != nil {
		t.Fatalf("NewArchivalService: %v", err)
	}
	ctx := context.Background()

	var ids []string
	for i := 0; i < 10; i++ {
		id, err := svc.Insert(ctx, 1, fmt.Sprintf("doc %d", i), time.Now())
		if err != nil {
			t.Fatalf("Insert: %v", err)
		}
		ids = append(ids, id)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 40)

	// Concurrently search while deleting documents from the same collection.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, id := range ids {
			_ = svc.Delete(ctx, 1, id)
		}
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if _, err := svc.Search(ctx, 1, "doc", 5); err != nil {
					errs <- err
				}
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Search should tolerate concurrent Delete without error, got: %v", err)
	}
}
