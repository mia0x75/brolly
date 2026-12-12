package resolver

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestCachingFlushIsolatesPendingLookups(t *testing.T) {
	for _, oldFirst := range []bool{false, true} {
		for _, retry := range []bool{false, true} {
			t.Run(fmt.Sprintf("old_first_%t_retry_%t", oldFirst, retry), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					oldRelease, newRelease := make(chan struct{}), make(chan struct{})
					var calls atomic.Int32
					backend := cacheMissBackend{resolve: func(_ context.Context, request *model.Request) (*model.Response, error) {
						call := calls.Add(1)
						if call == 1 {
							<-oldRelease
						} else {
							<-newRelease
						}
						answer := cacheMissAnswer(request)
						answer.Res.Answer[0].(*dns.A).A = net.IPv4(192, 0, 2, byte(call))

						return answer, nil
					}}
					r := newCacheMissResolver(t, backend)
					type result struct {
						response *model.Response
						err      error
					}
					resolve := func(done chan<- result) {
						request := newRequest("flush.example.", dns.Type(dns.TypeA))
						request.AskedAgain = retry
						response, err := r.Resolve(t.Context(), request)
						done <- result{response: response, err: err}
					}
					oldDone, newDone := make(chan result, 1), make(chan result, 1)
					go resolve(oldDone)
					synctest.Wait()
					r.FlushCaches(t.Context())
					go resolve(newDone)
					synctest.Wait()
					started := calls.Load()
					if oldFirst {
						close(oldRelease)
						synctest.Wait()
					}
					close(newRelease)
					synctest.Wait()
					if !oldFirst {
						close(oldRelease)
					}
					oldResult, newResult := <-oldDone, <-newDone
					require.NoError(t, oldResult.err)
					require.NoError(t, newResult.err)
					require.EqualValues(t, 2, started, "a query after flush must start a fresh lookup")
					require.Equal(t, "192.0.2.2", newResult.response.Res.Answer[0].(*dns.A).A.String())
					cached, err := r.Resolve(t.Context(), newRequest("flush.example.", dns.Type(dns.TypeA)))
					require.NoError(t, err)
					require.Equal(t, "192.0.2.2", cached.Res.Answer[0].(*dns.A).A.String(), "an older response must not repopulate the flushed cache")
					require.EqualValues(t, 2, calls.Load())
				})
			})
		}
	}
}
