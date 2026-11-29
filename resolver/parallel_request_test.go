package resolver

import (
	"context"
	"sync"
	"testing"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestParallelUpstreamsOwnTheirDNSMessages(t *testing.T) {
	request := newRequest("parallel.test.", dns.Type(dns.TypeA))
	request.Req.SetEdns0(1232, true)
	original := request.Req.String()
	seen := make(chan *model.Request, 2)
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	upstreams := make([]Resolver, 0, 2)
	for range 2 {
		next := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
			defer workers.Done()
			seen <- req
			<-start
			for range 100 {
				if _, err := req.Req.Pack(); err != nil {
					return nil, err
				}
			}

			return &model.Response{Res: new(dns.Msg).SetReply(req.Req)}, nil
		}}
		next.On("Resolve", mock.Anything).Return(nil, nil)
		upstreams = append(upstreams, next)
	}
	r := newParallelBestResolver(config.UpstreamGroup{}, upstreams)
	finished := make(chan error, 1)
	go func() {
		_, err := r.Resolve(t.Context(), request)
		finished <- err
	}()
	first, second := <-seen, <-seen
	close(start)
	workers.Wait()
	require.NoError(t, <-finished)
	require.NotSame(t, request, first)
	require.NotSame(t, first, second)
	require.NotSame(t, request.Req, first.Req)
	require.NotSame(t, first.Req.IsEdns0(), second.Req.IsEdns0())
	require.Equal(t, original, request.Req.String())
}
