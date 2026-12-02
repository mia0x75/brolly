package server

import (
	"context"
	"errors"
	"testing"
)

type bootstrapCloseRecorder struct {
	calls int
	err   error
}

func (c *bootstrapCloseRecorder) Close() error {
	c.calls++

	return c.err
}

func TestServerStopClosesOwnedBootstrap(t *testing.T) {
	closeErr := errors.New("bootstrap close failed")
	for _, tc := range []struct {
		name string
		err  error
	}{{"success", nil}, {"failure", closeErr}} {
		t.Run(tc.name, func(t *testing.T) {
			closer := &bootstrapCloseRecorder{err: tc.err}
			srv := &Server{bootstrap: closer}
			if err := srv.Stop(context.Background()); !errors.Is(err, tc.err) {
				t.Fatalf("Stop error = %v, want %v", err, tc.err)
			}
			if closer.calls != 1 {
				t.Fatalf("bootstrap close calls = %d, want 1", closer.calls)
			}
			if err := srv.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			if closer.calls != 1 {
				t.Fatalf("repeated Stop closed bootstrap %d times", closer.calls)
			}
		})
	}
}
