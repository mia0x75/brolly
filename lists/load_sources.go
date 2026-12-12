package lists

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/mia0x75/brolly/config"
)

const sourceEntriesBufferCap = 1000

// SourceLoader shares a source-concurrency limit across related load operations.
type SourceLoader struct {
	limit  uint
	active chan struct{}
}

// NewSourceLoader creates a loader with a source-concurrency limit.
func NewSourceLoader(limit uint) *SourceLoader {
	loader := &SourceLoader{limit: limit}
	if limit > 0 {
		loader.active = make(chan struct{}, limit)
	}

	return loader
}

// LoadSources streams entries from source readers to one writer. A zero limit
// allows every source to run concurrently.
func LoadSources[T any](ctx context.Context, sources []config.BytesSource, loader *SourceLoader,
	read func(int, config.BytesSource, chan<- T) error, add func(T),
) error {
	workers := len(sources)
	if loader != nil && loader.limit > 0 && uint(workers) > loader.limit {
		workers = int(loader.limit)
	}

	jobs := make(chan int, len(sources))
	for i := range sources {
		jobs <- i
	}
	close(jobs)

	entries := make(chan T, sourceEntriesBufferCap)
	errs := make([]error, len(sources))
	var panics loadPanics
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				errs[i] = loadSource(ctx, loader, i, sources, entries, read, &panics)
			}
		})
	}
	go func() {
		wg.Wait()
		close(entries)
	}()

	func() {
		defer panics.capture()
		for entry := range entries {
			add(entry)
		}
	}()
	// Drain readers after a writer panic so blocked sends can finish cleanup.
	for range entries {
	}
	panics.propagate()

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("producer error(s): %w", err)
	}

	return nil
}

func loadSource[T any](ctx context.Context, loader *SourceLoader, index int,
	sources []config.BytesSource, entries chan<- T,
	read func(int, config.BytesSource, chan<- T) error, panics *loadPanics,
) (err error) {
	if err := loader.acquire(ctx); err != nil {
		return err
	}
	defer loader.release()
	defer panics.capture()

	return read(index, sources[index], entries)
}

func (l *SourceLoader) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l == nil || l.active == nil {
		return nil
	}

	select {
	case l.active <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *SourceLoader) release() {
	if l != nil && l.active != nil {
		<-l.active
	}
}

func forEachListGroup(ctx context.Context, groups map[string][]config.BytesSource, limit uint,
	load func(context.Context, string, []config.BytesSource) error,
) error {
	type groupSources struct {
		name    string
		sources []config.BytesSource
	}
	items := make([]groupSources, 0, len(groups))
	for name, sources := range groups {
		items = append(items, groupSources{name: name, sources: sources})
	}

	workers := len(items)
	if limit > 0 && uint(workers) > limit {
		workers = int(limit)
	}
	jobs := make(chan int, len(items))
	for i := range items {
		jobs <- i
	}
	close(jobs)

	errs := make([]error, len(items))
	var panics loadPanics
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				if err := ctx.Err(); err != nil {
					errs[i] = err

					continue
				}

				func() {
					defer panics.capture()
					errs[i] = load(ctx, items[i].name, items[i].sources)
				}()
			}
		})
	}
	wg.Wait()
	panics.propagate()

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("group error(s): %w", err)
	}

	return nil
}

type loadPanics struct {
	mu     sync.Mutex
	values []any
}

func (p *loadPanics) capture() {
	if value := recover(); value != nil {
		p.mu.Lock()
		p.values = append(p.values, value)
		p.mu.Unlock()
	}
}

func (p *loadPanics) propagate() {
	if len(p.values) == 1 {
		panic(p.values[0])
	}
	if len(p.values) > 1 {
		panic(p.values)
	}
}
