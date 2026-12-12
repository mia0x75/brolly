package lists

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"

	"github.com/mia0x75/brolly/config"
)

func TestLoadSourcesConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit uint
		want  int
	}{{"bounded", 2, 2}, {"unlimited", 0, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan int, 3)
				release := make(chan struct{})
				done := make(chan error, 1)
				var consumed int
				go func() {
					done <- LoadSources(t.Context(), make([]config.BytesSource, 3), NewSourceLoader(tc.limit),
						func(i int, _ config.BytesSource, entries chan<- int) error {
							started <- i
							<-release
							entries <- i

							return nil
						}, func(int) { consumed++ })
				}()

				synctest.Wait()
				if got := len(started); got != tc.want {
					t.Fatalf("started %d sources, want %d", got, tc.want)
				}
				close(release)
				if err := <-done; err != nil || consumed != 3 {
					t.Fatalf("consumed %d entries, err %v", consumed, err)
				}
			})
		})
	}
}

func TestLoadSourcesConcurrentCallsShareLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loader := NewSourceLoader(2)
		sources := make([]config.BytesSource, 2)
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		done := make(chan error, 2)
		read := func(_ int, _ config.BytesSource, entries chan<- int) error {
			started <- struct{}{}
			<-release
			entries <- 1

			return os.ErrNotExist
		}
		for range 2 {
			go func() {
				done <- LoadSources(t.Context(), sources, loader, read, func(int) {})
			}()
		}

		synctest.Wait()
		startedBeforeRelease := len(started)
		close(release)
		for range 2 {
			if err := <-done; !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if startedBeforeRelease != 2 {
			t.Fatalf("started %d sources across concurrent loads, want 2", startedBeforeRelease)
		}
		if got := len(started); got != 4 {
			t.Fatalf("started %d sources total, want 4", got)
		}
	})
}

func TestLoadSourcesSkippedReadPreservesFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := func(i int, _ config.BytesSource, _ chan<- int) error {
		if i != 0 {
			t.Error("started a queued source after cancellation")
		}
		cancel()

		return os.ErrNotExist
	}
	err := LoadSources(ctx, make([]config.BytesSource, 2), NewSourceLoader(1), read, func(int) {})
	if !errors.Is(err, os.ErrNotExist) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected source failure and cancellation, got %v", err)
	}
}

func TestLoadSourcesLateCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	read := func(_ int, _ config.BytesSource, entries chan<- int) error {
		entries <- 1

		return nil
	}
	if err := LoadSources(ctx, make([]config.BytesSource, 1), NewSourceLoader(1), read, func(int) { cancel() }); err != nil {
		t.Fatalf("complete load discarded: %v", err)
	}
}

func TestLoadSourcesReaderPanic(t *testing.T) {
	var consumed int
	defer func() {
		if panicValue := recover(); panicValue != "reader panic" || consumed != 1 {
			t.Errorf("recovered %v after consuming %d entries", panicValue, consumed)
		}
	}()
	read := func(i int, _ config.BytesSource, entries chan<- int) error {
		if i == 0 {
			panic("reader panic")
		}
		entries <- i

		return nil
	}
	_ = LoadSources(t.Context(), make([]config.BytesSource, 2), NewSourceLoader(1), read, func(int) { consumed++ })
}

func TestLoadSourcesWriterPanicWaitsForReaderCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cleaned := make(chan struct{})
	read := func(_ int, _ config.BytesSource, entries chan<- int) error {
		defer close(cleaned)
		for i := range cap(entries) + 2 {
			select {
			case entries <- i:
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		return nil
	}
	calls := 0
	defer func() {
		if panicValue := recover(); panicValue != "writer panic" || calls != 1 {
			t.Errorf("recovered %v after %d writer calls", panicValue, calls)
		}
		select {
		case <-cleaned:
		default:
			t.Error("writer panic propagated before reader cleanup")
		}
	}()
	_ = LoadSources(ctx, make([]config.BytesSource, 1), NewSourceLoader(1), read,
		func(int) { calls++; panic("writer panic") })
}

func TestForEachListGroupConcurrency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		groups := map[string][]config.BytesSource{"a": nil, "b": nil, "c": nil}
		started := make(chan struct{}, len(groups))
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- forEachListGroup(t.Context(), groups, 2, func(context.Context, string, []config.BytesSource) error {
				started <- struct{}{}
				<-release

				return nil
			})
		}()

		synctest.Wait()
		if got := len(started); got != 2 {
			t.Fatalf("started %d groups, want 2", got)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := len(started); got != len(groups) {
			t.Fatalf("started %d groups, want %d", got, len(groups))
		}
	})
}

func TestForEachListGroupContinuesAfterPanic(t *testing.T) {
	loaded := false
	defer func() {
		if panicValue := recover(); panicValue != "group panic" || !loaded {
			t.Errorf("recovered %v, healthy group loaded: %t", panicValue, loaded)
		}
	}()
	err := forEachListGroup(t.Context(), map[string][]config.BytesSource{"bad": nil, "good": nil}, 1,
		func(_ context.Context, group string, _ []config.BytesSource) error {
			if group == "bad" {
				panic("group panic")
			}
			loaded = true

			return nil
		})
	t.Fatalf("expected panic after loading healthy group, got %v", err)
}
