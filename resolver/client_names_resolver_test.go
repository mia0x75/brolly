package resolver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"

	. "github.com/mia0x75/brolly/helpertest"
	. "github.com/mia0x75/brolly/model"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestClientNamesCoalesceColdLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil)
		require.NoError(t, err)
		var calls atomic.Int32
		release := make(chan struct{})
		upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
			calls.Add(1)
			<-release
			msg := new(dns.Msg).SetReply(req.Req)
			msg.Answer = []dns.RR{&dns.PTR{Hdr: dns.RR_Header{Ttl: 60}, Ptr: "client.example."}}

			return &Response{Res: msg}, nil
		}}
		upstream.On("Resolve", mock.Anything).Return(nil, nil)
		client.externalResolver = upstream
		const count = 64
		results := make(chan []string, count)
		for range count {
			go func() { results <- client.getClientNames(t.Context(), &Request{ClientIP: net.ParseIP("192.0.2.10")}) }()
		}
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Errorf("cold lookup burst made %d upstream calls, want 1", got)
		}
		close(release)
		for range count {
			names := <-results
			require.Equal(t, []string{"client.example"}, names)
			names[0] = "changed"
		}
		require.Equal(t, []string{"client.example"}, client.getClientNames(t.Context(), &Request{ClientIP: net.ParseIP("192.0.2.10")}))
	})
}

func TestClientNamesRecoverPolicyAfterFailedLookup(t *testing.T) {
	for _, failure := range []string{"temporary error", "canceled", "server failure"} {
		t.Run(failure, func(t *testing.T) {
			client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			upstream := &mockResolver{ResolveFn: func(ctx context.Context, req *Request) (*Response, error) {
				calls++
				msg := new(dns.Msg).SetReply(req.Req)
				if calls == 1 {
					switch failure {
					case "temporary error":
						return nil, errors.New("temporary reverse lookup failure")
					case "canceled":
						cancel()

						return nil, ctx.Err()
					case "server failure":
						msg.Rcode = dns.RcodeServerFailure

						return &Response{Res: msg}, nil
					}
				}
				msg.Answer = []dns.RR{&dns.PTR{Hdr: dns.RR_Header{Ttl: 60}, Ptr: "restricted-client."}}

				return &Response{Res: msg}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			client.externalResolver = upstream
			blocking, err := NewBlockingResolver(t.Context(), config.Blocking{
				BlockType:         "NXDOMAIN",
				ClientGroupsBlock: map[string][]string{"restricted-client": {"restricted"}},
				Denylists: map[string][]config.BytesSource{
					"restricted": {{Type: config.BytesSourceTypeText, From: "blocked.example"}},
				},
			}, systemResolverBootstrap)
			require.NoError(t, err)
			defer blocking.status.enableTimer.Stop()
			next := &mockResolver{}
			next.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
			blocking.Next(next)
			client.Next(blocking)

			request := newRequestWithClient("blocked.example.", A, "192.0.2.10")
			_, err = client.Resolve(ctx, request)
			require.NoError(t, err)
			require.Equal(t, []string{"192.0.2.10"}, request.ClientNames)

			reply, err := client.Resolve(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, ResponseTypeBLOCKED, reply.RType, "a healthy lookup must restore the name policy immediately")
			require.Equal(t, []string{"restricted-client"}, request.ClientNames)
			request.ClientNames[0] = "changed-on-first-result"
			for range 2 {
				reply, err = client.Resolve(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, ResponseTypeBLOCKED, reply.RType)
				require.Equal(t, []string{"restricted-client"}, request.ClientNames)
				request.ClientNames[0] = "changed-on-cache-hit"
			}
			require.Equal(t, 2, calls, "successful names must remain cached independently of returned slices")
		})
	}
}

func TestClientNamesConcurrentCancellation(t *testing.T) {
	for _, cancelLeader := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel leader %t", cancelLeader), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil)
				require.NoError(t, err)
				release := make(chan struct{})
				var calls, canceled atomic.Int32
				upstream := &mockResolver{ResolveFn: func(ctx context.Context, req *Request) (*Response, error) {
					calls.Add(1)
					select {
					case <-ctx.Done():
						canceled.Add(1)

						return nil, ctx.Err()
					case <-release:
						msg := new(dns.Msg).SetReply(req.Req)
						msg.Answer = []dns.RR{&dns.PTR{Hdr: dns.RR_Header{Ttl: 60}, Ptr: "client.example."}}

						return &Response{Res: msg}, nil
					}
				}}
				upstream.On("Resolve", mock.Anything).Return(nil, nil)
				client.externalResolver = upstream
				leader, cancelFirst := context.WithCancel(t.Context())
				defer cancelFirst()
				follower, cancelSecond := context.WithCancel(t.Context())
				defer cancelSecond()
				first, second := make(chan []string, 1), make(chan []string, 1)
				lookup := func(ctx context.Context, out chan<- []string) {
					out <- client.getClientNames(ctx, &Request{ClientIP: net.ParseIP("192.0.2.10")})
				}
				go lookup(leader, first)
				synctest.Wait()
				go lookup(follower, second)
				synctest.Wait()
				if cancelLeader {
					cancelFirst()
				} else {
					cancelSecond()
				}
				synctest.Wait()
				if cancelLeader {
					require.Equal(t, []string{"192.0.2.10"}, <-first)
					require.Equal(t, int32(1), canceled.Load())
				} else {
					require.Equal(t, []string{"192.0.2.10"}, <-second)
					require.Zero(t, canceled.Load())
				}
				close(release)
				if cancelLeader {
					require.Equal(t, []string{"client.example"}, <-second)
					require.Equal(t, int32(2), calls.Load())
				} else {
					require.Equal(t, []string{"client.example"}, <-first)
					require.Equal(t, int32(1), calls.Load())
				}
			})
		})
	}
}

func TestClientNamesLocalOverridesExternalCache(t *testing.T) {
	for _, kind := range []string{"positive", "negative", "IP fallback"} {
		t.Run(kind, func(t *testing.T) {
			local := stubReverseLookuper{}
			client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil, local)
			require.NoError(t, err)
			calls := 0
			if kind != "IP fallback" {
				upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
					calls++
					msg := new(dns.Msg).SetReply(req.Req)
					if kind == "positive" {
						msg.Answer = []dns.RR{&dns.PTR{Hdr: dns.RR_Header{Ttl: 60}, Ptr: "external.example."}}
					} else {
						msg.Rcode = dns.RcodeNameError
						msg.Ns = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Ttl: 60}, Minttl: 60}}
					}

					return &Response{Res: msg}, nil
				}}
				upstream.On("Resolve", mock.Anything).Return(nil, nil)
				client.externalResolver = upstream
			}
			request := &Request{ClientIP: net.ParseIP("192.0.2.10")}
			external := client.getClientNames(t.Context(), request)
			for _, name := range []string{"old.example", "new.example"} {
				local["192.0.2.10"] = []string{name}
				require.Equal(t, []string{name}, client.getClientNames(t.Context(), request))
			}
			delete(local, "192.0.2.10")
			require.Equal(t, external, client.getClientNames(t.Context(), request))
			if kind != "IP fallback" {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestClientNamesRecoverWorkerPanic(t *testing.T) {
	client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil)
	require.NoError(t, err)
	calls := 0
	upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
		calls++
		if calls == 1 {
			panic("reverse resolver failed")
		}
		msg := new(dns.Msg).SetReply(req.Req)
		msg.Answer = []dns.RR{&dns.PTR{Ptr: "recovered.example."}}

		return &Response{Res: msg}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	client.externalResolver = upstream
	request := &Request{ClientIP: net.ParseIP("192.0.2.10")}
	require.Equal(t, []string{"192.0.2.10"}, client.getClientNames(t.Context(), request))
	require.Equal(t, []string{"recovered.example"}, client.getClientNames(t.Context(), request))
}

func BenchmarkClientNamesMapping(b *testing.B) {
	for _, size := range []int{0, 32, 1000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			mapping := make(map[string][]net.IP, size)
			for i := range size {
				mapping[fmt.Sprintf("client%d", i)] = []net.IP{net.IPv4(192, 0, byte(i>>8), byte(i))}
			}
			client, err := NewClientNamesResolver(b.Context(), config.ClientLookup{ClientnameIPMapping: mapping}, defaultUpstreamsConfig, nil)
			require.NoError(b, err)
			request := &Request{ClientIP: net.ParseIP("192.0.0.0")}
			b.ReportAllocs()
			for b.Loop() {
				client.getClientNames(b.Context(), request)
			}
		})
	}
}

var _ = Describe("ClientResolver", Label("clientNamesResolver"), func() {
	var (
		sut       *ClientNamesResolver
		sutConfig config.ClientLookup
		m         *mockResolver

		ctx      context.Context
		cancelFn context.CancelFunc
	)

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	JustBeforeEach(func() {
		var err error

		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		sut, err = NewClientNamesResolver(ctx, sutConfig, defaultUpstreamsConfig, nil)
		Expect(err).Should(Succeed())
		m = &mockResolver{}
		m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
		sut.Next(m)
	})

	Describe("IsEnabled", func() {
		It("is false", func() {
			Expect(sut.IsEnabled()).Should(BeFalse())
		})
	})

	Describe("LogConfig", func() {
		It("should log something", func() {
			logger, hook := log.NewMockLogger()

			sut.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})

	Describe("Resolve client name from request clientID", func() {
		BeforeEach(func() {
			sutConfig = config.ClientLookup{}
		})
		AfterEach(func() {
			// next resolver will be called
			m.AssertExpectations(GinkgoT())
		})

		It("should use clientID if set", func() {
			request := newRequestWithClientID("google1.de.", dns.Type(dns.TypeA), "1.2.3.4", "client123")
			Expect(sut.Resolve(ctx, request)).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

			Expect(request.ClientNames).Should(ConsistOf("client123"))
		})
		It("should use IP as fallback if clientID not set", func() {
			request := newRequestWithClientID("google2.de.", dns.Type(dns.TypeA), "1.2.3.4", "")
			Expect(sut.Resolve(ctx, request)).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

			Expect(request.ClientNames).Should(ConsistOf("1.2.3.4"))
		})
	})
	Describe("Resolve client name with custom name mapping", Label("XXX"), func() {
		BeforeEach(func() {
			sutConfig = config.ClientLookup{
				ClientnameIPMapping: map[string][]net.IP{
					"client7": {
						net.ParseIP("1.2.3.4"), net.ParseIP("1.2.3.5"), net.ParseIP("2a02:590:505:4700:2e4f:1503:ce74:df78"),
					},
					"client8": {
						net.ParseIP("1.2.3.5"),
					},
				},
			}
		})
		AfterEach(func() {
			// next resolver will be called
			m.AssertExpectations(GinkgoT())
		})

		It("should resolve defined name with ipv4 address", func() {
			request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "1.2.3.4")
			Expect(sut.Resolve(ctx, request)).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

			Expect(request.ClientNames).Should(ConsistOf("client7"))
		})

		It("should resolve defined name with ipv6 address", func() {
			request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "2a02:590:505:4700:2e4f:1503:ce74:df78")
			Expect(sut.Resolve(ctx, request)).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

			Expect(request.ClientNames).Should(ConsistOf("client7"))
		})
		It("should resolve multiple names defined names", func() {
			request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "1.2.3.5")
			Expect(sut.Resolve(ctx, request)).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

			Expect(request.ClientNames).Should(ConsistOf("client7", "client8"))
		})

		It("should keep mapped client names in a stable order after cache refresh", func() {
			request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "1.2.3.5")
			for range 100 {
				sut.FlushCache()
				_, err := sut.Resolve(ctx, request)
				Expect(err).Should(Succeed())
				Expect(request.ClientNames).Should(Equal([]string{"client7", "client8"}))
			}
		})
	})

	Describe("Resolve client name via rDNS lookup", func() {
		var testUpstream *MockUDPUpstreamServer

		AfterEach(func() {
			// next resolver will be called
			m.AssertExpectations(GinkgoT())
		})

		Context("Without order", func() {
			When("Client has one name", func() {
				BeforeEach(func() {
					testUpstream = NewMockUDPUpstreamServer().
						WithAnswerRR("25.178.168.192.in-addr.arpa. 600 IN PTR host1")

					sutConfig = config.ClientLookup{
						Upstream: testUpstream.Start(),
					}
				})

				JustBeforeEach(func() {
					// Don't count the resolver test
					testUpstream.ResetCallCount()
				})

				It("should resolve client name", func() {
					By("first request", func() {
						request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
						Expect(sut.Resolve(ctx, request)).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
								),
							)

						Expect(request.ClientNames).Should(ConsistOf("host1"))
					})

					By("second request", func() {
						request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
						Expect(sut.Resolve(ctx, request)).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
								),
							)

						Expect(request.ClientNames).Should(ConsistOf("host1"))
						// use cache -> call count 1
						Expect(testUpstream.GetCallCount()).Should(Equal(1))
					})

					By("reset cache", func() {
						sut.FlushCache()
					})

					By("third request", func() {
						request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
						Expect(sut.Resolve(ctx, request)).
							Should(
								SatisfyAll(
									HaveResponseType(ResponseTypeRESOLVED),
									HaveReturnCode(dns.RcodeSuccess),
								),
							)

						// no cache -> call count 2
						Expect(request.ClientNames).Should(ConsistOf("host1"))
						Expect(testUpstream.GetCallCount()).Should(Equal(2))
					})
				})
			})

			When("Client has multiple names", func() {
				BeforeEach(func() {
					testUpstream = NewMockUDPUpstreamServer().
						WithAnswerRR("25.178.168.192.in-addr.arpa. 600 IN PTR myhost1", "25.178.168.192.in-addr.arpa. 600 IN PTR myhost2")

					sutConfig = config.ClientLookup{
						Upstream: testUpstream.Start(),
					}
				})

				JustBeforeEach(func() {
					// Don't count the resolver test
					testUpstream.ResetCallCount()
				})

				It("should resolve all client names", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(request.ClientNames).Should(ConsistOf("myhost1", "myhost2"))
					Expect(testUpstream.GetCallCount()).Should(Equal(1))
				})
			})
		})
		Context("with order", func() {
			BeforeEach(func() {
				sutConfig = config.ClientLookup{
					SingleNameOrder: []uint{2, 1},
				}
			})
			When("Client has one name", func() {
				BeforeEach(func() {
					testUpstream = NewMockUDPUpstreamServer().
						WithAnswerRR("25.178.168.192.in-addr.arpa. 600 IN PTR host1")

					sutConfig.Upstream = testUpstream.Start()
				})

				JustBeforeEach(func() {
					// Don't count the resolver test
					testUpstream.ResetCallCount()
				})

				It("should resolve client name", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(request.ClientNames).Should(ConsistOf("host1"))
					Expect(testUpstream.GetCallCount()).Should(Equal(1))
				})
			})
			When("Client has multiple names", func() {
				BeforeEach(func() {
					testUpstream = NewMockUDPUpstreamServer().
						WithAnswerRR("25.178.168.192.in-addr.arpa. 600 IN PTR myhost1", "25.178.168.192.in-addr.arpa. 600 IN PTR myhost2")

					sutConfig.Upstream = testUpstream.Start()
				})

				JustBeforeEach(func() {
					// Don't count the resolver test
					testUpstream.ResetCallCount()
				})

				It("should resolve the client name depending to defined order", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(request.ClientNames).Should(ConsistOf("myhost2"))
					Expect(testUpstream.GetCallCount()).Should(Equal(1))
				})
			})
		})

		Context("Error cases", func() {
			When("Upstream can't resolve client name via rDNS", func() {
				BeforeEach(func() {
					testUpstream = NewMockUDPUpstreamServer().
						WithAnswerError(dns.RcodeNameError)

					sutConfig = config.ClientLookup{
						Upstream: testUpstream.Start(),
					}
				})

				JustBeforeEach(func() {
					// Don't count the resolver test
					testUpstream.ResetCallCount()
				})

				It("should use fallback for client name", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(request.ClientNames).Should(ConsistOf("192.168.178.25"))
					Expect(testUpstream.GetCallCount()).Should(Equal(1))
				})
			})
			When("Upstream produces error", func() {
				JustBeforeEach(func() {
					sutConfig = config.ClientLookup{}
					clientMockResolver := &mockResolver{}
					clientMockResolver.On("Resolve", mock.Anything).Return(nil, errors.New("error"))
					sut.externalResolver = clientMockResolver
				})
				It("should use fallback for client name", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(request.ClientNames).Should(ConsistOf("192.168.178.25"))
				})
			})

			When("Client has no IP", func() {
				BeforeEach(func() {
					sutConfig = config.ClientLookup{}
				})
				It("should resolve no names", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					Expect(request.ClientNames).Should(BeEmpty())
				})
			})

			When("No upstream is defined", func() {
				BeforeEach(func() {
					sutConfig = config.ClientLookup{}
				})
				It("should use fallback for client name", func() {
					request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.178.25")
					Expect(sut.Resolve(ctx, request)).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(request.ClientNames).Should(ConsistOf("192.168.178.25"))
				})
			})
		})
	})
	Describe("Resolve client name from local reverse lookup", func() {
		AfterEach(func() {
			// next resolver will be called
			m.AssertExpectations(GinkgoT())
		})

		When("a local lookuper has a name for the client IP", func() {
			BeforeEach(func() {
				sutConfig = config.ClientLookup{}
			})
			JustBeforeEach(func() {
				sut.reverseLookupers = []reverseLookuper{
					stubReverseLookuper{"192.168.1.11": {"unifi"}},
				}
			})

			It("uses the local name", func() {
				request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.1.11")
				Expect(sut.Resolve(ctx, request)).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), HaveReturnCode(dns.RcodeSuccess)))

				Expect(request.ClientNames).Should(ConsistOf("unifi"))
			})

			It("does not query the external upstream when a local name is found", func() {
				external := &mockResolver{} // no expectation set: must not be called
				sut.externalResolver = external

				request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.1.11")
				_, err := sut.Resolve(ctx, request)
				Expect(err).Should(Succeed())

				Expect(request.ClientNames).Should(ConsistOf("unifi"))
				external.AssertNotCalled(GinkgoT(), "Resolve", mock.Anything)
			})
		})

		When("multiple lookupers are configured", func() {
			BeforeEach(func() {
				sutConfig = config.ClientLookup{}
			})
			JustBeforeEach(func() {
				sut.reverseLookupers = []reverseLookuper{
					stubReverseLookuper{},                          // no match
					stubReverseLookuper{"192.168.1.11": {"unifi"}}, // match
				}
			})

			It("uses the first lookuper that returns a name", func() {
				request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.1.11")
				Expect(sut.Resolve(ctx, request)).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), HaveReturnCode(dns.RcodeSuccess)))

				Expect(request.ClientNames).Should(ConsistOf("unifi"))
			})
		})

		When("a static client mapping also matches", func() {
			BeforeEach(func() {
				sutConfig = config.ClientLookup{
					ClientnameIPMapping: map[string][]net.IP{
						"static-name": {net.ParseIP("192.168.1.11")},
					},
				}
			})
			JustBeforeEach(func() {
				sut.reverseLookupers = []reverseLookuper{
					stubReverseLookuper{"192.168.1.11": {"local-name"}},
				}
			})

			It("prefers the static mapping over the local lookup", func() {
				request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.1.11")
				Expect(sut.Resolve(ctx, request)).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), HaveReturnCode(dns.RcodeSuccess)))

				Expect(request.ClientNames).Should(ConsistOf("static-name"))
			})
		})

		When("singleNameOrder is set", func() {
			BeforeEach(func() {
				sutConfig = config.ClientLookup{SingleNameOrder: []uint{2, 1}}
			})
			JustBeforeEach(func() {
				sut.reverseLookupers = []reverseLookuper{
					stubReverseLookuper{"192.168.1.11": {"name1", "name2"}},
				}
			})

			It("applies the order to the local result", func() {
				request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.1.11")
				Expect(sut.Resolve(ctx, request)).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), HaveReturnCode(dns.RcodeSuccess)))

				Expect(request.ClientNames).Should(ConsistOf("name2"))
			})
		})

		When("no lookuper has a name and no upstream is defined", func() {
			BeforeEach(func() {
				sutConfig = config.ClientLookup{}
			})
			JustBeforeEach(func() {
				sut.reverseLookupers = []reverseLookuper{stubReverseLookuper{}}
			})

			It("falls back to the client IP", func() {
				request := newRequestWithClient("google.de.", dns.Type(dns.TypeA), "192.168.1.11")
				Expect(sut.Resolve(ctx, request)).
					Should(SatisfyAll(HaveResponseType(ResponseTypeRESOLVED), HaveReturnCode(dns.RcodeSuccess)))

				Expect(request.ClientNames).Should(ConsistOf("192.168.1.11"))
			})
		})
	})

	Describe("Connstruction", func() {
		When("upstream is invalid", func() {
			It("errors during construction", func() {
				b := newTestBootstrap(ctx, &dns.Msg{Rcode: dns.RcodeServerFailure})

				upstreamsCfg := defaultUpstreamsConfig
				upstreamsCfg.Init.Strategy = config.InitStrategyFailOnError

				r, err := NewClientNamesResolver(ctx, config.ClientLookup{
					Upstream: config.Upstream{Host: "example.com"},
				}, upstreamsCfg, b)

				Expect(err).Should(HaveOccurred())
				Expect(r).Should(BeNil())
			})
		})
	})
})

// stubReverseLookuper is an in-memory reverseLookuper for tests, mapping IP string to host names.
type stubReverseLookuper map[string][]string

func (s stubReverseLookuper) LookupReverse(ip net.IP) []string {
	return s[ip.String()]
}
