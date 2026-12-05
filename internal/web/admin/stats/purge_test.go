package stats

import (
	"context"
	"testing"
	"time"
)

// A purge is made after a change: neither a stored value nor a load that
// started before the change may answer a later request.
func TestPurgeDropsEntriesAndLoadsInProgress(t *testing.T) {
	t.Parallel()
	c := newCache[string, int](time.Hour, 4, time.Now)
	ctx := context.Background()
	load := func(v int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) { return v, nil }
	}
	get := func(key string, v int) int {
		t.Helper()
		got, _, _, err := c.get(ctx, key, load(v))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	get("stored", 1)
	c.purge()
	if got := get("stored", 2); got != 2 {
		t.Fatalf("after a purge: %d, want a new load", got)
	}

	started, release := make(chan struct{}), make(chan struct{})
	first := make(chan int)
	go func() {
		v, _, _, _ := c.get(ctx, "slow", func(context.Context) (int, error) {
			close(started)
			<-release
			return 1, nil
		})
		first <- v
	}()
	<-started
	c.purge()
	if got := get("slow", 2); got != 2 {
		t.Fatalf("a request after the purge joined the older load: %d", got)
	}
	close(release)
	if got := <-first; got != 1 {
		t.Fatalf("the older caller got %d", got)
	}
	if got := get("slow", 3); got != 2 {
		t.Fatalf("the older load replaced the newer value: %d", got)
	}
}
