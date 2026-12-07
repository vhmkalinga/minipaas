package logs

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFollowSeesEveryLineOnce(t *testing.T) {
	hub, err := NewHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l, err := hub.Open("app-v1")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(l, "early 1\r\nearly 2\n") // \r\n must give one line, not two

	const readers = 5
	results := make([][]string, readers)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = hub.Follow(context.Background(), "app-v1", func(s string) error {
				results[i] = append(results[i], s)
				return nil
			})
		}(i)
	}
	for i := 0; i < 200; i++ {
		fmt.Fprintf(l, "line %d\n", i)
	}
	fmt.Fprint(l, "progress 10%\rprogress 100%\rtrailing")
	l.Close()

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readers did not finish after Close")
	}

	want := 2 + 200 + 3
	for i, r := range results {
		if len(r) != want {
			t.Fatalf("reader %d got %d lines, want %d", i, len(r), want)
		}
		if r[0] != "early 1" || r[1] != "early 2" || r[len(r)-1] != "trailing" {
			t.Fatalf("reader %d: unexpected lines %q ... %q", i, r[:2], r[len(r)-1])
		}
	}

	// After the in-memory copy is dropped, replay from the file matches.
	hub.mu.Lock()
	delete(hub.live, "app-v1")
	hub.mu.Unlock()
	var replay []string
	_ = hub.Follow(context.Background(), "app-v1", func(s string) error { replay = append(replay, s); return nil })
	if strings.Join(replay, "\n") != strings.Join(results[0], "\n") {
		t.Fatalf("file replay differs from live stream")
	}
}
