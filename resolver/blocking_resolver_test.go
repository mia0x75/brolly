package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/cache"
	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/evt"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/lists"
	"github.com/mia0x75/brolly/log"
	. "github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBlockingClientIdentifierWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name, key, client string
		names             []string
	}{
		{name: "unspaced control", key: "192.0.2.1,192.0.2.2", client: "192.0.2.2"},
		{name: "spaces and tabs", key: " 192.0.2.1 , \t192.0.2.2 ", client: "192.0.2.2"},
		{name: "IPv6", key: " 2001:0DB8:0:0:0:0:0:1 ", client: "2001:db8::1"},
		{name: "CIDR", key: " 192.0.2.0/24 ", client: "192.0.2.2"},
		{name: "IPv6 CIDR", key: " 2001:DB8::/64 ", client: "2001:db8::1"},
		{name: "literal name", key: " Laptop , Tablet ", client: "198.51.100.2", names: []string{"TaBlEt"}},
		{name: "name glob", key: " Laptop-* , Tablet-* ", client: "198.51.100.2", names: []string{"TABLET-ONE"}},
		{name: "FQDN", key: " DEVICE.Example ", client: "192.0.2.2"},
		{name: "default", key: " default ", client: "198.51.100.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := fmt.Sprintf("upstreams:\n  groups: {default: [192.0.2.53]}\nblocking:\n  blockType: NXDOMAIN\n  denylists:\n    restricted:\n      - |\n        blocked.example\n  clientGroupsBlock:\n    %q: [restricted]\n", tc.key)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			cfg, err := config.LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.NoError(t, err)
			r, err := NewBlockingResolver(t.Context(), cfg.Blocking, &Bootstrap{})
			require.NoError(t, err)
			upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
				msg := new(dns.Msg).SetReply(req.Req)
				if req.Req.Question[0].Name == "device.example." && req.Req.Question[0].Qtype == dns.TypeA {
					msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Ttl: 60}, A: net.IPv4(192, 0, 2, 2)}}
				}

				return &Response{Res: msg}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			r.Next(upstream)
			response, err := r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, tc.client, tc.names...))
			require.NoError(t, err)
			require.Equal(t, ResponseTypeBLOCKED, response.RType)
			if tc.name != "default" {
				response, err = r.Resolve(t.Context(), newRequestWithClient("blocked.example.", A, "198.51.100.9", "unlisted"))
				require.NoError(t, err)
				require.Equal(t, ResponseTypeRESOLVED, response.RType, "normalization must not give unrelated clients this policy")
			}
		})
	}
}

func TestBlockingResponseTargetsAndAddressHints(t *testing.T) {
	for _, tc := range []struct {
		name    string
		record  string
		allowed string
		reason  string
		blocked bool
	}{
		{name: "A", record: "A 192.0.2.123", blocked: true},
		{name: "AAAA", record: "AAAA 2001:db8::123", blocked: true},
		{name: "HTTPS IPv4", record: "HTTPS 1 . ipv4hint=192.0.2.1,192.0.2.123", blocked: true},
		{name: "SVCB IPv6", record: "SVCB 1 . ipv6hint=2001:db8::1,2001:db8::123", blocked: true},
		{name: "HTTPS IPv6", record: "HTTPS 1 . ipv6hint=2001:db8::123", blocked: true},
		{name: "SVCB IPv4", record: "SVCB 1 . ipv4hint=192.0.2.123", blocked: true},
		{name: "allowed hint", record: "HTTPS 1 . ipv4hint=192.0.2.123", allowed: "192.0.2.123"},
		{name: "allowed hint does not hide denied hint", record: "HTTPS 1 . ipv4hint=192.0.2.123 ipv6hint=2001:db8::123", allowed: "192.0.2.123", blocked: true},
		{name: "no hints", record: "HTTPS 1 . alpn=h2"},
		{name: "root alias", record: "SVCB 0 ."},
		{name: "permitted target", record: "HTTPS 1 target.example."},
		{name: "HTTPS service target", record: "HTTPS 1 blocked.example. ipv4hint=192.0.2.1", reason: "HTTPS", blocked: true},
		{name: "HTTPS alias target", record: "HTTPS 0 blocked.example.", reason: "HTTPS", blocked: true},
		{name: "SVCB service target", record: "SVCB 1 blocked.example. ipv6hint=2001:db8::1", reason: "SVCB", blocked: true},
		{name: "SVCB alias target", record: "SVCB 0 blocked.example.", reason: "SVCB", blocked: true},
		{name: "mixed case target", record: "HTTPS 1 BLOCKED.EXAMPLE.", reason: "HTTPS", blocked: true},
		{name: "allowed target", record: "HTTPS 1 blocked.example. ipv4hint=192.0.2.1", allowed: "blocked.example"},
		{name: "allowed target does not hide denied hint", record: "HTTPS 1 blocked.example. ipv4hint=192.0.2.123", allowed: "blocked.example", blocked: true},
		{name: "allowed hint does not hide denied target", record: "SVCB 1 blocked.example. ipv4hint=192.0.2.123", allowed: "192.0.2.123", reason: "SVCB", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Blocking{
				Denylists:         map[string][]config.BytesSource{"default": {config.TextBytesSource("blocked.example\n192.0.2.123\n2001:db8::123")}},
				Allowlists:        map[string][]config.BytesSource{"default": {config.TextBytesSource(tc.allowed)}},
				ClientGroupsBlock: map[string][]string{"default": {"default"}},
				Loading:           config.SourceLoading{Init: config.Init{Strategy: config.InitStrategyFailOnError}, Concurrency: 1},
				BlockType:         "nxdomain",
			}
			deny, allow, err := newListCaches(t.Context(), cfg, nil)
			require.NoError(t, err)
			r := &BlockingResolver{
				configurable: withConfig(&cfg), typed: withType("blocking"),
				denylistMatcher: deny, allowlistMatcher: allow, status: &status{},
				clientGroups: newClientGroupsIndex(cfg), blockHandler: nxDomainBlockHandler{BlockTimeSec: 60},
			}
			rr, err := dns.NewRR("host.example. 60 IN " + tc.record)
			require.NoError(t, err)
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).Return(&Response{Res: &dns.Msg{Answer: []dns.RR{rr}}}, nil).Once()
			r.Next(upstream)
			response, err := r.Resolve(t.Context(), newRequestWithClient("host.example.", dns.Type(rr.Header().Rrtype), "198.51.100.1"))
			require.NoError(t, err)
			if tc.blocked {
				require.Equal(t, ResponseTypeBLOCKED, response.RType)
				reason := tc.reason
				if reason == "" {
					reason = "IP"
				}
				require.Contains(t, response.Reason, "BLOCKED "+reason+" (")
			} else {
				require.Equal(t, ResponseTypeRESOLVED, response.RType)
			}
		})
	}
}

func TestDisableBlockingRejectsNegativeDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Blocking{}
		r := &BlockingResolver{configurable: withConfig(&cfg), status: &status{enabled: true, enableTimer: time.NewTimer(time.Hour)}}
		defer r.EnableBlocking(t.Context())
		require.ErrorContains(t, r.DisableBlocking(t.Context(), -time.Minute, nil), "negative")
		require.True(t, r.BlockingStatus().Enabled)
		require.NoError(t, r.DisableBlocking(t.Context(), time.Minute, nil))
		before := r.BlockingStatus()
		require.ErrorContains(t, r.DisableBlocking(t.Context(), -time.Second, nil), "negative")
		require.Equal(t, before, r.BlockingStatus())
		time.Sleep(time.Minute)
		synctest.Wait()
		require.True(t, r.BlockingStatus().Enabled)
	})
}

func TestDisableBlockingRejectedGroupPreservesRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Blocking{}
		r := &BlockingResolver{configurable: withConfig(&cfg), status: &status{enabled: true, enableTimer: time.NewTimer(time.Hour)}}
		require.NoError(t, r.DisableBlocking(t.Context(), time.Minute, []string{"default"}))
		require.ErrorContains(t, r.DisableBlocking(t.Context(), 0, []string{"default", "unknown"}), "unknown")
		require.False(t, r.BlockingStatus().Enabled)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.True(t, r.BlockingStatus().Enabled)
	})
}

func TestFQDNClientPolicyRecoversAfterLookupFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Blocking{ClientGroupsBlock: map[string][]string{"device.example": {"restricted"}}}
		r := &BlockingResolver{typed: withType("blocking"), clientGroups: newClientGroupsIndex(cfg)}
		var healthy atomic.Bool
		upstream := &mockResolver{ResolveFn: func(_ context.Context, req *Request) (*Response, error) {
			if !healthy.Load() {
				return nil, errors.New("temporary lookup failure")
			}
			msg := new(dns.Msg).SetReply(req.Req)
			if req.Req.Question[0].Qtype == dns.TypeA {
				msg.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Ttl: 5}, A: net.IPv4(192, 0, 2, 10)}}
			}

			return &Response{Res: msg}, nil
		}}
		upstream.On("Resolve", mock.Anything).Return(nil, nil)
		r.Next(upstream)
		entries := cache.NewCacheWithOnExpired[[]net.IP](cache.Options{CleanupInterval: time.Second},
			r.queryForFQIdentifierIPs)
		r.fqdnIPCache = entries
		entries.Start(t.Context())
		defer entries.Stop()
		r.initFQDNIPCache(t.Context())
		require.Equal(t, 1, entries.TotalCount(), "failed lookups must retain their refresh schedule")
		request := &Request{ClientIP: net.IPv4(192, 0, 2, 10)}
		for _, available := range []bool{true, false, true} {
			healthy.Store(available)
			time.Sleep(2 * defaultBlockingCleanUpInterval)
			synctest.Wait()
			groups := r.collectGroupsForClient(t.Context(), request)
			if available {
				require.Len(t, groups, 1)
			} else {
				require.Empty(t, groups)
			}
		}
	})
}

func TestBlockingClientLiteralPolicies(t *testing.T) {
	for _, tc := range []struct {
		name        string
		identifiers map[string][]string
		clientIP    string
		clientNames []string
		wantGroups  []string
	}{
		{name: "expanded IPv6", identifiers: map[string][]string{
			"2001:0DB8:0000:0000:0000:0000:0000:0001": {"one"},
		}, clientIP: "2001:db8::1", wantGroups: []string{"one"}},
		{name: "compressed IPv6", identifiers: map[string][]string{
			"2001:db8::1": {"one"},
		}, clientIP: "2001:0db8:0:0:0:0:0:1", wantGroups: []string{"one"}},
		{name: "IPv4 mapped IPv6", identifiers: map[string][]string{
			"::ffff:c000:201": {"one"},
		}, clientIP: "192.0.2.1", wantGroups: []string{"one"}},
		{name: "aliases merge groups", identifiers: map[string][]string{
			"2001:db8::1": {"one"}, "2001:0db8:0:0:0:0:0:1,tablet": {"two"},
		}, clientIP: "2001:db8::1", wantGroups: []string{"one", "two"}},
		{name: "literal name", identifiers: map[string][]string{
			"Laptop": {"one"},
		}, clientIP: "2001:db8::2", clientNames: []string{"LAPTOP"}, wantGroups: []string{"one"}},
		{name: "glob name", identifiers: map[string][]string{
			"laptop[0-9]*": {"one"},
		}, clientIP: "2001:db8::2", clientNames: []string{"Laptop42"}, wantGroups: []string{"one"}},
		{name: "IPv6 CIDR", identifiers: map[string][]string{
			"2001:0db8:0:0::/64": {"one"},
		}, clientIP: "2001:db8::2", wantGroups: []string{"one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Blocking{
				BlockType: "NXDOMAIN", ClientGroupsBlock: tc.identifiers,
				Denylists: map[string][]config.BytesSource{
					"one": {{Type: config.BytesSourceTypeText, From: "one.example"}},
					"two": {{Type: config.BytesSourceTypeText, From: "two.example"}},
				},
			}
			r, err := NewBlockingResolver(t.Context(), cfg, systemResolverBootstrap)
			require.NoError(t, err)
			defer r.status.enableTimer.Stop()
			next := &mockResolver{}
			next.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
			r.Next(next)
			for _, group := range tc.wantGroups {
				request := newRequestWithClient(group+".example.", A, tc.clientIP, tc.clientNames...)
				reply, err := r.Resolve(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, ResponseTypeBLOCKED, reply.RType)
				require.Equal(t, dns.RcodeNameError, reply.Res.Rcode)
				groups, _ := r.groupsToCheckForClient(t.Context(), request)
				require.Equal(t, tc.wantGroups, groups)
			}
		})
	}
}

var (
	group1File, group2File, defaultGroupFile *TmpFile
	tmpDir                                   *TmpFolder
)

var _ = BeforeSuite(func() {
	tmpDir = NewTmpFolder("BlockingResolver")
	group1File = tmpDir.CreateStringFile("group1File", "DOMAIN1.com")
	group2File = tmpDir.CreateStringFile("group2File", "blocked2.com")
	defaultGroupFile = tmpDir.CreateStringFile("defaultGroupFile",
		"blocked3.com",
		"123.145.123.145",
		"2001:db8:85a3:08d3::370:7344",
		"badcnamedomain.com")
})

var _ = Describe("BlockingResolver", Label("blockingResolver"), func() {
	var (
		sut        *BlockingResolver
		sutConfig  config.Blocking
		m          *mockResolver
		mockAnswer *dns.Msg
		ctx        context.Context
		cancelFn   context.CancelFunc
	)

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		sutConfig = config.Blocking{
			BlockType: "ZEROIP",
			BlockTTL:  config.Duration(time.Minute),
		}

		mockAnswer = new(dns.Msg)
	})

	JustBeforeEach(func() {
		var err error

		m = &mockResolver{}
		m.On("Resolve", mock.Anything).Return(&Response{Res: mockAnswer}, nil)

		sut, err = NewBlockingResolver(ctx, sutConfig, systemResolverBootstrap)
		Expect(err).Should(Succeed())
		sut.Next(m)
	})

	Describe("IsEnabled", func() {
		It("is false", func() {
			Expect(sut.IsEnabled()).Should(BeFalse())
		})
	})

	Describe("Resolve when blocking is not configured", func() {
		It("delegates straight to the next resolver", func() {
			Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "client1"))).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeRESOLVED),
						HaveReturnCode(dns.RcodeSuccess),
					),
				)

			m.AssertExpectations(GinkgoT())
		})
	})

	Describe("LogConfig", func() {
		It("should log something", func() {
			logger, hook := log.NewMockLogger()

			sut.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})

	Describe("Events", func() {
		BeforeEach(func() {
			sutConfig = config.Blocking{
				BlockType: "ZEROIP",
				BlockTTL:  config.Duration(time.Minute),
				Denylists: map[string][]config.BytesSource{
					"gr1": config.NewBytesSources(group1File.Path),
					"gr2": config.NewBytesSources(group2File.Path),
				},
			}
		})
		When("List is refreshed", func() {
			It("event should be fired", func() {
				groupCnt := make(map[string]int)
				err := Bus().Subscribe(BlockingCacheGroupChanged, func(listType lists.ListCacheType, group string, cnt int) {
					groupCnt[group] = cnt
				})
				Expect(err).Should(Succeed())

				// recreate to trigger a reload
				sut, err = NewBlockingResolver(ctx, sutConfig, systemResolverBootstrap)
				Expect(err).Should(Succeed())

				Eventually(groupCnt, "1s").Should(HaveLen(2))
			})
		})
		When("a subscriber registers after the initial list load", func() {
			It("receives the current list counts again on ApplicationStarted", func() {
				// sut is already built in JustBeforeEach, so the load-time
				// BlockingCacheGroupChanged events have fired and a subscriber that
				// registers now (like the later-built stats resolver) has missed them.
				// The re-publish runs in a goroutine, so guard the map: the handler
				// writes it concurrently with the Eventually poll that reads it.
				var mu sync.Mutex
				groupCnt := make(map[string]int)
				snapshot := func() map[string]int {
					mu.Lock()
					defer mu.Unlock()

					return maps.Clone(groupCnt)
				}
				handler := func(_ lists.ListCacheType, group string, cnt int) {
					mu.Lock()
					defer mu.Unlock()
					groupCnt[group] = cnt
				}
				Expect(Bus().Subscribe(BlockingCacheGroupChanged, handler)).Should(Succeed())
				DeferCleanup(func() {
					_ = Bus().Unsubscribe(BlockingCacheGroupChanged, handler)
				})

				// the late subscriber has not seen any counts yet
				Expect(snapshot()).Should(BeEmpty())

				Bus().Publish(ApplicationStarted, "version", "buildtime")

				Eventually(snapshot, "1s").Should(SatisfyAll(
					HaveKeyWithValue("gr1", 1),
					HaveKeyWithValue("gr2", 1),
				))
			})
		})
	})

	Describe("Resolving FQDN client identifiers", func() {
		When("rebinding protection is enabled", func() {
			It("exempts identifier lookups by chain position while client queries stay filtered", func() {
				// DDNS-to-LAN identifiers in clientGroupsBlock resolve to private
				// IPs via the general upstreams; the rebinding resolver sits ABOVE
				// blocking in the server chain (see createQueryResolver), so the
				// internal lookups enter the chain below it and bypass it
				mockAnswer.Answer = []dns.RR{rebindTestA("nas.ddns.example.com.", "192.168.1.5")}
				rebinding := NewRebindingProtectionResolver(config.RebindingProtection{Enable: true})
				chain := Chain(rebinding, sut, m)

				ips, _ := sut.queryForFQIdentifierIPs(ctx, "nas.ddns.example.com")
				Expect(ips).ShouldNot(BeNil())
				Expect(*ips).ShouldNot(BeEmpty())
				Expect((*ips)[0].String()).Should(Equal("192.168.1.5"))

				// the same name queried by a client passes the full chain and is blocked
				Expect(chain.Resolve(ctx, newRequestWithClient("nas.ddns.example.com.", A, "192.168.1.5"))).
					Should(HaveResponseType(ResponseTypeREBIND))
			})
		})
	})

	Describe("Blocking with full-qualified client name", func() {
		BeforeEach(func() {
			sutConfig = config.Blocking{
				BlockType: "ZEROIP",
				BlockTTL:  config.Duration(time.Minute),
				Denylists: map[string][]config.BytesSource{
					"gr1": config.NewBytesSources(group1File.Path),
					"gr2": config.NewBytesSources(group2File.Path),
				},
				ClientGroupsBlock: map[string][]string{
					"default":            {"gr1"},
					"full.qualified.com": {"gr2"},
				},
			}
		})

		When("Full-qualified group name is used", func() {
			It("should block request", func() {
				m.AnswerFn = func(t dns.Type, qName string) (*dns.Msg, error) {
					if t == dns.Type(dns.TypeA) && qName == "full.qualified.com." {
						return util.NewMsgWithAnswer(qName, 60*60, A, "192.168.178.39")
					}

					return nil, nil //nolint:nilnil
				}
				Bus().Publish(ApplicationStarted, "")
				Eventually(func(g Gomega) {
					g.Expect(sut.Resolve(ctx, newRequestWithClient("blocked2.com.", A, "192.168.178.39", "client1"))).
						Should(And(
							BeDNSRecord("blocked2.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 60)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
						))
				}, "3s", "100ms").Should(Succeed())
			})
		})
	})

	Describe("Blocking with fast init strategy", func() {
		BeforeEach(func() {
			sutConfig = config.Blocking{
				BlockType: "ZEROIP",
				BlockTTL:  config.Duration(time.Minute),
				Denylists: map[string][]config.BytesSource{
					"gr1": {config.TextBytesSource("/regex/")},
				},
				ClientGroupsBlock: map[string][]string{
					"default": {"gr1"},
				},
				Loading: config.SourceLoading{
					Init: config.Init{Strategy: config.InitStrategyFast},
				},
			}
		})

		When("Domain is on the denylist", func() {
			It("should block request", func() {
				Eventually(sut.Resolve).
					WithContext(ctx).
					WithArguments(newRequestWithClient("regex.com.", dns.Type(dns.TypeA), "1.2.1.2", "client1")).
					Should(
						SatisfyAll(
							BeDNSRecord("regex.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 60)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
	})

	Describe("Log privacy", func() {
		var recorder *log.Recorder

		// loggedText renders every captured record with its fields, as a log line would show them
		loggedText := func() string {
			var sb strings.Builder

			for _, record := range recorder.Records() {
				sb.WriteString(record.Message)
				for key, value := range log.RecordFields(record) {
					fmt.Fprintf(&sb, " %s=%v", key, value)
				}

				sb.WriteString("\n")
			}

			return sb.String()
		}

		BeforeEach(func() {
			allowFile := tmpDir.CreateStringFile("privacyAllowFile", "allowed1.com")

			sutConfig = config.Blocking{
				BlockType:  "ZEROIP",
				BlockTTL:   config.Duration(time.Minute),
				Denylists:  map[string][]config.BytesSource{"gr1": config.NewBytesSources(group1File.Path, defaultGroupFile.Path)},
				Allowlists: map[string][]config.BytesSource{"gr1": config.NewBytesSources(allowFile.Path)},
				ClientGroupsBlock: map[string][]string{
					"default": {"gr1"},
				},
			}

			util.LogPrivacy.Store(true)
			DeferCleanup(func() { util.LogPrivacy.Store(false) })

			var logger *slog.Logger
			logger, recorder = log.NewMockLogger()
			ctx, _ = log.NewCtx(ctx, logger)
		})

		It("should not log the blocked domain", func() {
			Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "client1"))).
				Should(
					SatisfyAll(
						HaveResponseType(ResponseTypeBLOCKED),
						// the response itself is not log output and keeps the matched rule
						HaveReason("BLOCKED (gr1: domain1.com)"),
					),
				)

			Expect(loggedText()).Should(ContainSubstring("blocking request 'BLOCKED (gr1)'"))
			Expect(loggedText()).ShouldNot(ContainSubstring("domain1"))
		})

		It("should not log the allowlisted domain", func() {
			Expect(sut.Resolve(ctx, newRequestWithClient("allowed1.com.", A, "1.2.1.2", "client1"))).
				Should(HaveResponseType(ResponseTypeRESOLVED))

			Expect(loggedText()).Should(ContainSubstring("domain is allowlisted"))
			Expect(loggedText()).ShouldNot(ContainSubstring("allowed1"))
		})

		It("should log the blocked domain when log privacy is disabled", func() {
			util.LogPrivacy.Store(false)

			Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "client1"))).
				Should(HaveResponseType(ResponseTypeBLOCKED))

			Expect(loggedText()).Should(ContainSubstring("blocking request 'BLOCKED (gr1: domain1.com)'"))
		})

		When("the response contains a CNAME on the denylist", func() {
			BeforeEach(func() {
				rr1, _ := dns.NewRR("example.com 300 IN CNAME domain.com")
				rr2, _ := dns.NewRR("domain.com 300 IN CNAME badcnamedomain.com")
				rr3, _ := dns.NewRR("badcnamedomain.com 300 IN A 125.125.125.125")
				mockAnswer = new(dns.Msg)
				mockAnswer.Answer = []dns.RR{rr1, rr2, rr3}
			})

			It("should not log the CNAME target", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "client1"))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED CNAME (gr1: badcnamedomain.com)"),
						),
					)

				Expect(loggedText()).Should(ContainSubstring("blocking request 'BLOCKED CNAME (gr1)'"))
				Expect(loggedText()).ShouldNot(ContainSubstring("badcnamedomain"))
			})
		})
	})

	Describe("Blocking requests", func() {
		BeforeEach(func() {
			sutConfig = config.Blocking{
				BlockTTL: config.Duration(6 * time.Hour),
				Denylists: map[string][]config.BytesSource{
					"gr1":          config.NewBytesSources(group1File.Path),
					"gr2":          config.NewBytesSources(group2File.Path),
					"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
				},
				ClientGroupsBlock: map[string][]string{
					"Client1":         {"gr1"},
					"client2,client3": {"gr1"},
					"client3":         {"gr2"},
					"192.168.178.55":  {"gr1"},
					"altName":         {"gr2"},
					"10.43.8.67/28":   {"gr1"},
					"wildcard[0-9]*":  {"gr1"},
					"default":         {"defaultGroup"},
				},
				BlockType: "ZeroIP",
			}
		})

		When("client name is defined in client groups block", func() {
			It("should block the A query if domain is on the denylist (single)", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "client1"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block the A query if domain is on the denylist (multipart 1)", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "client2"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block the A query if domain is on the denylist (multipart 2)", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "client3"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block the A query if domain is on the denylist (merged)", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked2.com.", A, "1.2.1.2", "client3"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked2.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr2: blocked2.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block the AAAA query if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", AAAA, "1.2.1.2", "client1"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", AAAA, "::"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block the HTTPS query if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", HTTPS, "1.2.1.2", "client1"))).
					Should(HaveReturnCode(dns.RcodeNameError))
			})
			It("should block the MX query if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", MX, "1.2.1.2", "client1"))).
					Should(HaveReturnCode(dns.RcodeNameError))
			})
		})

		When("Client ip is defined in client groups block", func() {
			It("should block the query if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "192.168.178.55", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
		When("Client CIDR (10.43.8.64 - 10.43.8.79) is defined in client groups block", func() {
			It("should not block the query for 10.43.8.63 if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "10.43.8.63", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// was delegated to next resolver
				m.AssertExpectations(GinkgoT())
			})
			It("should not block the query for 10.43.8.80 if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "10.43.8.80", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// was delegated to next resolver
				m.AssertExpectations(GinkgoT())
			})
		})

		When("Client CIDR (10.43.8.64 - 10.43.8.79) is defined in client groups block", func() {
			It("should block the query for 10.43.8.64 if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "10.43.8.64", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block the query for 10.43.8.79 if domain is on the denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "10.43.8.79", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("Client has multiple names and for each name a client group block definition exists", func() {
			It("should block query if domain is in one group", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "client1", "altname"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
			It("should block query if domain is in another group too", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked2.com.", A, "1.2.1.2", "client1", "altName"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked2.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr2: blocked2.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
		When("Client name matches wildcard", func() {
			It("should block query if domain is in one group", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "wildcard1name"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (gr1: domain1.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("Default group is defined", func() {
			It("should block domains from default group for each client", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("BlockType is NxDomain", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockTTL: config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					BlockType: "NxDomain",
				}
			})

			It("should return NXDOMAIN with SOA if query is blocked", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeNameError),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
							HaveAuthority(),
							HaveSOARecord(60, 60), // 1 minute = 60 seconds
						),
					)
			})
		})

		When("BlockType is Refused", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockTTL: config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					BlockType: "Refused",
				}
			})

			It("should return REFUSED without any records if query is blocked", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							WithTransform(ToAuthority, BeEmpty()),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeRefused),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
						),
					)
			})

			// Unlike zeroIP and custom IPs, which fall back to NXDOMAIN for anything
			// but A/AAAA, refused answers every query type the same way.
			DescribeTable("should return REFUSED for every query type",
				func(qType dns.Type) {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", qType, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								WithTransform(ToAuthority, BeEmpty()),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReturnCode(dns.RcodeRefused),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
							),
						)
				},
				Entry("AAAA", AAAA),
				Entry("TXT", TXT),
				Entry("MX", MX),
				Entry("HTTPS", HTTPS),
			)
		})

		When("BlockType is NXDOMAIN with custom BlockTTL", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType: "NxDomain",
					BlockTTL:  config.Duration(time.Hour * 2), // 2 hours = 7200 seconds
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
				}
			})

			It("should return NXDOMAIN with SOA containing custom TTL", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeNameError),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
							HaveAuthority(),
							HaveSOARecord(7200, 7200), // 2 hours in seconds
						),
					)
			})
		})

		When("BlockTTL is set", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					BlockTTL: config.Duration(time.Second * 1234),
				}
			})

			It("should return answer with specified TTL", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 1234)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
						),
					)
			})

			When("BlockType is custom IP", func() {
				BeforeEach(func() {
					sutConfig.BlockType = "12.12.12.12"
				})

				It("should return custom IP with specified TTL", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "12.12.12.12"),
								HaveTTL(BeNumerically("==", 1234)),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
							),
						)
				})
			})
		})

		When("BlockType is custom IP", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockTTL: config.Duration(6 * time.Hour),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					BlockType: "12.12.12.12, 2001:0db8:85a3:0000:0000:8a2e:0370:7334",
				}
			})

			It("should return ipv4 address for A query if query is blocked", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", A, "12.12.12.12"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
						),
					)
			})

			It("should return ipv6 address for AAAA query if query is blocked", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", AAAA, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", AAAA, "2001:db8:85a3::8a2e:370:7334"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
						),
					)
			})
		})

		When("BlockType is custom IP only for ipv4", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					BlockType: "12.12.12.12",
					BlockTTL:  config.Duration(6 * time.Hour),
				}
			})

			It("should use fallback for ipv6 and return zero ip", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", AAAA, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", AAAA, "::"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
						),
					)
			})
		})

		When("Denylist contains IP", func() {
			When("IP4", func() {
				BeforeEach(func() {
					// return defined IP as response
					mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 300, A, "123.145.123.145")
				})
				It("should block query, if lookup result contains denylisted IP", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("example.com.", A, "0.0.0.0"),
								HaveTTL(BeNumerically("==", 21600)),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveReason("BLOCKED IP (defaultGroup: 123.145.123.145)"),
							),
						)
				})
			})
			When("IP6", func() {
				BeforeEach(func() {
					// return defined IP as response
					mockAnswer, _ = util.NewMsgWithAnswer(
						"example.com.", 300,
						AAAA, "2001:0db8:85a3:08d3::0370:7344",
					)
				})
				It("should block query, if lookup result contains denylisted IP", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", AAAA, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("example.com.", AAAA, "::"),
								HaveTTL(BeNumerically("==", 21600)),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveReason("BLOCKED IP (defaultGroup: 2001:db8:85a3:8d3::370:7344)"),
							),
						)
				})
			})
		})

		When("denylist contains domain which is CNAME in response", func() {
			BeforeEach(func() {
				// reconfigure mock, to return CNAMEs
				rr1, _ := dns.NewRR("example.com 300 IN CNAME domain.com")
				rr2, _ := dns.NewRR("domain.com 300 IN CNAME badcnamedomain.com")
				rr3, _ := dns.NewRR("badcnamedomain.com 300 IN A 125.125.125.125")
				mockAnswer = new(dns.Msg)
				mockAnswer.Answer = []dns.RR{rr1, rr2, rr3}
			})
			It("should block the query, if response contains a CNAME with domain on a denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("example.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 21600)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED CNAME (defaultGroup: badcnamedomain.com)"),
						),
					)
			})
		})
	})

	Describe("Schedule-based blocking", func() {
		When("schedule is currently active", func() {
			BeforeEach(func() {
				// Create a schedule that's always active (all days, all hours)
				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					Schedules: map[string]config.Schedule{
						"always": {
							Weekdays: []config.Weekday{
								config.Weekday(time.Sunday),
								config.Weekday(time.Monday),
								config.Weekday(time.Tuesday),
								config.Weekday(time.Wednesday),
								config.Weekday(time.Thursday),
								config.Weekday(time.Friday),
								config.Weekday(time.Saturday),
							},
						},
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					ListSchedules: map[string][]string{
						"defaultGroup": {"always"},
					},
				}
			})

			It("should block the request", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 60)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("schedule is not currently active", func() {
			BeforeEach(func() {
				// Create a schedule for a day/time that is definitely not now
				// Pick a weekday 3 days from now to avoid overnight spillover edge cases
				notToday := (time.Now().Weekday() + 3) % 7

				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					Schedules: map[string]config.Schedule{
						"never-now": {
							Start:    "00:00",
							End:      "00:01",
							Weekdays: []config.Weekday{config.Weekday(notToday)},
						},
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					ListSchedules: map[string][]string{
						"defaultGroup": {"never-now"},
					},
				}
			})

			It("should not block the request", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("mixing scheduled and unscheduled groups", func() {
			BeforeEach(func() {
				notToday := (time.Now().Weekday() + 3) % 7

				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"gr1":          config.NewBytesSources(group1File.Path),
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					Schedules: map[string]config.Schedule{
						"never-now": {
							Start:    "00:00",
							End:      "00:01",
							Weekdays: []config.Weekday{config.Weekday(notToday)},
						},
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup", "gr1"},
					},
					ListSchedules: map[string][]string{
						"defaultGroup": {"never-now"}, // inactive
					},
				}
			})

			It("should block via the always-active group", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 60)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})

			It("should not block via the inactive scheduled group", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("multiple list schedules are configured", func() {
			BeforeEach(func() {
				notToday := (time.Now().Weekday() + 3) % 7

				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"gr1":          config.NewBytesSources(group1File.Path),
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					Schedules: map[string]config.Schedule{
						"always": {
							Weekdays: []config.Weekday{
								config.Weekday(time.Sunday),
								config.Weekday(time.Monday),
								config.Weekday(time.Tuesday),
								config.Weekday(time.Wednesday),
								config.Weekday(time.Thursday),
								config.Weekday(time.Friday),
								config.Weekday(time.Saturday),
							},
						},
						"never-now": {
							Start:    "00:00",
							End:      "00:01",
							Weekdays: []config.Weekday{config.Weekday(notToday)},
						},
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"gr1", "defaultGroup"},
					},
					ListSchedules: map[string][]string{
						"gr1":          {"always"},
						"defaultGroup": {"never-now"},
					},
				}
			})

			It("should block the list with an active schedule", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("domain1.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 60)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})

			It("should not block the list with an inactive schedule", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("a list has multiple schedules (OR logic)", func() {
			BeforeEach(func() {
				notToday := (time.Now().Weekday() + 3) % 7

				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					Schedules: map[string]config.Schedule{
						"always": {
							Weekdays: []config.Weekday{
								config.Weekday(time.Sunday),
								config.Weekday(time.Monday),
								config.Weekday(time.Tuesday),
								config.Weekday(time.Wednesday),
								config.Weekday(time.Thursday),
								config.Weekday(time.Friday),
								config.Weekday(time.Saturday),
							},
						},
						"never-now": {
							Start:    "00:00",
							End:      "00:01",
							Weekdays: []config.Weekday{config.Weekday(notToday)},
						},
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					ListSchedules: map[string][]string{
						"defaultGroup": {"never-now", "always"},
					},
				}
			})

			It("should block because at least one schedule is active", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
							HaveTTL(BeNumerically("==", 60)),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})

		When("listSchedules references unknown schedule names", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
					Denylists: map[string][]config.BytesSource{
						"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					},
					Schedules: map[string]config.Schedule{},
					ClientGroupsBlock: map[string][]string{
						"default": {"defaultGroup"},
					},
					ListSchedules: map[string][]string{
						"defaultGroup": {"typo-schedule"},
					},
				}
			})

			It("should treat the group as inactive instead of always-active", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
	})

	Describe("Allowlisting", func() {
		When("Requested domain is on black and allowlist", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType:  "ZEROIP",
					BlockTTL:   config.Duration(time.Minute),
					Denylists:  map[string][]config.BytesSource{"gr1": config.NewBytesSources(group1File.Path)},
					Allowlists: map[string][]config.BytesSource{"gr1": config.NewBytesSources(group1File.Path)},
					ClientGroupsBlock: map[string][]string{
						"default": {"gr1"},
					},
				}
			})
			It("Should not be blocked", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				// was delegated to next resolver
				m.AssertExpectations(GinkgoT())
			})
		})

		When("Only allowlist is defined", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType: "zeroIP",
					BlockTTL:  config.Duration(60 * time.Second),
					Allowlists: map[string][]config.BytesSource{
						"gr1": config.NewBytesSources(group1File.Path),
						"gr2": config.NewBytesSources(group2File.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default":    {"gr1"},
						"one-client": {"gr1"},
						"two-client": {"gr2"},
						"all-client": {"gr1", "gr2"},
					},
				}
			})
			It("should block everything else except domains on the allowlist with default group", func() {
				By("querying domain on the allowlist", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// was delegated to next resolver
					m.AssertExpectations(GinkgoT())
				})

				By("querying another domain, which is not on the allowlist", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("google.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("google.com.", A, "0.0.0.0"),
								HaveTTL(BeNumerically("==", 60)),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveReason("BLOCKED (ALLOWLIST ONLY)"),
							),
						)

					Expect(m.Calls).Should(HaveLen(1))
				})
			})
			It("should block everything else except domains on the allowlist "+
				"if multiple allowlist only groups are defined", func() {
				By("querying domain on the allowlist", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "one-client"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// was delegated to next resolver
					m.AssertExpectations(GinkgoT())
				})

				By("querying another domain, which is not on the allowlist", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked2.com.", A, "1.2.1.2", "one-client"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked2.com.", A, "0.0.0.0"),
								HaveTTL(BeNumerically("==", 60)),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReturnCode(dns.RcodeSuccess),
								HaveReason("BLOCKED (ALLOWLIST ONLY)"),
							),
						)
					Expect(m.Calls).Should(HaveLen(1))
				})
			})
			It("should block everything else except domains on the allowlist "+
				"if multiple allowlist only groups are defined", func() {
				By("querying domain on the allowlist group 1", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "all-client"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					// was delegated to next resolver
					m.AssertExpectations(GinkgoT())
				})

				By("querying another domain, which is in the allowlist group 1", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked2.com.", A, "1.2.1.2", "all-client"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
					Expect(m.Calls).Should(HaveLen(2))
				})
			})
		})

		// A client that has a denylist group uses its allowlists as exceptions to that
		// denylist, not as a whitelist: an allowlist-only group mixed into such a client
		// must not put the whole client into "allow nothing else" mode.
		When("An allowlist-only group is combined with a denylist group for the same client", func() {
			var mixedDenyFile, mixedAllowFile *TmpFile

			BeforeEach(func() {
				mixedDenyFile = tmpDir.CreateStringFile("mixedDenyFile", "ads.example.com", "social.example.com")
				mixedAllowFile = tmpDir.CreateStringFile("mixedAllowFile", "social.example.com")

				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(60 * time.Second),
					Denylists: map[string][]config.BytesSource{
						"ads": config.NewBytesSources(mixedDenyFile.Path),
					},
					Allowlists: map[string][]config.BytesSource{
						"exceptions": config.NewBytesSources(mixedAllowFile.Path),
					},
					ClientGroupsBlock: map[string][]string{
						"default": {"ads"},
						"laptop":  {"ads", "exceptions"},
					},
				}
			})

			It("resolves a domain that is on neither list", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("wikipedia.org.", A, "1.2.1.2", "laptop"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				m.AssertExpectations(GinkgoT())
			})

			It("still blocks a denylisted domain, naming the group that blocked it", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("ads.example.com.", A, "1.2.1.2", "laptop"))).
					Should(
						SatisfyAll(
							BeDNSRecord("ads.example.com.", A, "0.0.0.0"),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED (ads: ads.example.com)"),
						),
					)
			})

			It("allows a domain the allowlist-only group excepts from the other group's denylist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("social.example.com.", A, "1.2.1.2", "laptop"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				m.AssertExpectations(GinkgoT())
			})

			It("leaves clients that do not have the allowlist-only group unaffected", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("social.example.com.", A, "1.2.1.3", "phone"))).
					Should(
						SatisfyAll(
							BeDNSRecord("social.example.com.", A, "0.0.0.0"),
							HaveResponseType(ResponseTypeBLOCKED),
							HaveReturnCode(dns.RcodeSuccess),
							HaveReason("BLOCKED (ads: social.example.com)"),
						),
					)
			})

			// Deactivating the denylist group must not promote the remaining allowlist
			// into a whitelist: disabling blocking can only ever block less, never more.
			It("does not switch to allowlist-only mode when the denylist group is disabled", func() {
				Expect(sut.DisableBlocking(ctx, 0, []string{"ads"})).Should(Succeed())

				Expect(sut.Resolve(ctx, newRequestWithClient("wikipedia.org.", A, "1.2.1.2", "laptop"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)

				m.AssertExpectations(GinkgoT())
			})
		})

		When("IP address is on black and allowlist", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType:  "ZEROIP",
					BlockTTL:   config.Duration(time.Minute),
					Denylists:  map[string][]config.BytesSource{"gr1": config.NewBytesSources(group1File.Path)},
					Allowlists: map[string][]config.BytesSource{"gr1": config.NewBytesSources(defaultGroupFile.Path)},
					ClientGroupsBlock: map[string][]string{
						"default": {"gr1"},
					},
				}
				mockAnswer, _ = util.NewMsgWithAnswer("example.com.", 300, A, "123.145.123.145")
			})
			It("should not block if DNS answer contains IP from the allowlist", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							BeDNSRecord("example.com.", A, "123.145.123.145"),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				// was delegated to next resolver
				m.AssertExpectations(GinkgoT())
			})
		})
	})

	Describe("Delegate request to next resolver", func() {
		BeforeEach(func() {
			sutConfig = config.Blocking{
				BlockType: "ZEROIP",
				BlockTTL:  config.Duration(time.Minute),
				Denylists: map[string][]config.BytesSource{"gr1": config.NewBytesSources(group1File.Path)},
				ClientGroupsBlock: map[string][]string{
					"default": {"gr1"},
				},
			}
		})
		AfterEach(func() {
			// was delegated to next resolver
			m.AssertExpectations(GinkgoT())
		})
		When("domain is not on the denylist", func() {
			It("should delegate to next resolver", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
		When("no lists defined", func() {
			BeforeEach(func() {
				sutConfig = config.Blocking{
					BlockType: "ZEROIP",
					BlockTTL:  config.Duration(time.Minute),
				}
			})
			It("should delegate to next resolver", func() {
				Expect(sut.Resolve(ctx, newRequestWithClient("example.com.", A, "1.2.1.2", "unknown"))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
			})
		})
	})

	Describe("Control status via API", func() {
		BeforeEach(func() {
			sutConfig = config.Blocking{
				Denylists: map[string][]config.BytesSource{
					"defaultGroup": config.NewBytesSources(defaultGroupFile.Path),
					"group1":       config.NewBytesSources(group1File.Path),
				},
				ClientGroupsBlock: map[string][]string{
					"default": {"defaultGroup", "group1"},
				},
				BlockType: "ZeroIP",
			}
		})
		When("Disable blocking is called", func() {
			It("no query should be blocked", func() {
				By("Perform query to ensure that the blocking status is active (defaultGroup)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})

				By("Perform query to ensure that the blocking status is active (group1)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("domain1.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (group1: domain1.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})

				By("Calling Rest API to deactivate all groups", func() {
					err := sut.DisableBlocking(context.TODO(), 0, []string{})
					Expect(err).Should(Succeed())
				})

				By("perform the same query again (defaultGroup)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					m.AssertExpectations(GinkgoT())
					m.AssertNumberOfCalls(GinkgoT(), "Resolve", 1)
				})

				By("perform the same query again (group1)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					m.AssertExpectations(GinkgoT())
					m.AssertNumberOfCalls(GinkgoT(), "Resolve", 2)
				})

				By("Calling Rest API to deactivate only defaultGroup", func() {
					err := sut.DisableBlocking(context.TODO(), 0, []string{"defaultGroup"})
					Expect(err).Should(Succeed())
				})

				By("perform the same query again (defaultGroup)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					m.AssertExpectations(GinkgoT())
					m.AssertNumberOfCalls(GinkgoT(), "Resolve", 3)
				})

				By("Perform query to ensure that the blocking status is active (group1)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("domain1.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (group1: domain1.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
			})
		})

		When("Disable blocking for all groups is called with a duration parameter", func() {
			It("No query should be blocked only for passed amount of time", func() {
				By("Perform query to ensure that the blocking status is active (defaultGroup)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
				By("Perform query to ensure that the blocking status is active (group1)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("domain1.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (group1: domain1.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})

				By("Calling Rest API to deactivate blocking for 0.5 sec", func() {
					err := sut.DisableBlocking(ctx, 500*time.Millisecond, []string{})
					Expect(err).Should(Succeed())
					Expect(sut.BlockingStatus().Enabled).Should(BeFalse())
				})

				By("perform the same query again to ensure that this query will not be blocked (defaultGroup)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					m.AssertExpectations(GinkgoT())
					m.AssertNumberOfCalls(GinkgoT(), "Resolve", 1)
				})
				By("perform the same query again to ensure that this query will not be blocked (group1)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					m.AssertExpectations(GinkgoT())
					m.AssertNumberOfCalls(GinkgoT(), "Resolve", 2)
				})

				By("Wait for blocking to resume and perform the same query again", func() {
					Eventually(func() bool {
						return sut.BlockingStatus().Enabled
					}, time.Second).Should(BeTrue())

					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("domain1.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (group1: domain1.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
			})
		})

		When("Disable blocking for one group is called with a duration parameter", func() {
			It("No query should be blocked only for passed amount of time", func() {
				By("Perform query to ensure that the blocking status is active (defaultGroup)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
				By("Perform query to ensure that the blocking status is active (group1)", func() {
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("domain1.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (group1: domain1.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})

				By("Calling Rest API to deactivate blocking for one group for 0.5 sec", func() {
					err := sut.DisableBlocking(ctx, 500*time.Millisecond, []string{"group1"})
					Expect(err).Should(Succeed())
					status := sut.BlockingStatus()
					Expect(status.Enabled).Should(BeFalse())
					Expect(status.DisabledGroups).Should(ConsistOf("group1"))
				})

				By("perform the same query again to ensure that this query will not be blocked (defaultGroup)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
				By("perform the same query again to ensure that this query will not be blocked (group1)", func() {
					// now is blocking disabled, query the url again
					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								HaveNoAnswer(),
								HaveResponseType(ResponseTypeRESOLVED),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					m.AssertExpectations(GinkgoT())
					m.AssertNumberOfCalls(GinkgoT(), "Resolve", 1)
				})

				By("Wait for blocking to resume and perform the same query again", func() {
					Eventually(func() bool {
						return sut.BlockingStatus().Enabled
					}, time.Second).Should(BeTrue())

					Expect(sut.Resolve(ctx, newRequestWithClient("blocked3.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("blocked3.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (defaultGroup: blocked3.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)

					Expect(sut.Resolve(ctx, newRequestWithClient("domain1.com.", A, "1.2.1.2", "unknown"))).
						Should(
							SatisfyAll(
								BeDNSRecord("domain1.com.", A, "0.0.0.0"),
								HaveResponseType(ResponseTypeBLOCKED),
								HaveReason("BLOCKED (group1: domain1.com)"),
								HaveReturnCode(dns.RcodeSuccess),
							),
						)
				})
			})
		})

		When("Disable blocking is called with wrong group name", func() {
			It("should fail", func() {
				err := sut.DisableBlocking(context.TODO(), 500*time.Millisecond, []string{"unknownGroupName"})
				Expect(err).Should(HaveOccurred())
			})
		})

		When("Blocking status is called", func() {
			It("should return correct status", func() {
				By("enable blocking via API", func() {
					sut.EnableBlocking(context.TODO())
				})

				By("Query blocking status via API should return 'enabled'", func() {
					result := sut.BlockingStatus()
					Expect(result.Enabled).Should(BeTrue())
				})

				By("disable blocking via API", func() {
					err := sut.DisableBlocking(context.TODO(), 500*time.Millisecond, []string{})
					Expect(err).Should(Succeed())
				})

				By("Query blocking status via API again should return 'disabled'", func() {
					result := sut.BlockingStatus()

					Expect(result.Enabled).Should(BeFalse())
				})
			})
		})

		When("Blocking status is queried during a temporary disable", func() {
			It("should report the remaining time until the automatic re-enable", func() {
				By("disable blocking for 30 seconds", func() {
					Expect(sut.DisableBlocking(context.TODO(), 30*time.Second, []string{})).Should(Succeed())
				})

				By("the status should report the remaining seconds", func() {
					result := sut.BlockingStatus()

					Expect(result.Enabled).Should(BeFalse())
					Expect(result.AutoEnableInSec).Should(BeNumerically(">", 0))
					Expect(result.AutoEnableInSec).Should(BeNumerically("<=", 30))
				})

				By("the remaining time should never be reported as 0 while the re-enable is pending", func() {
					// The timer fires a moment after the deadline, so in that
					// window the status still has to tell that a re-enable is
					// scheduled: 0 seconds means "disabled indefinitely".
					sut.status.lock.Lock()
					sut.status.disableEnd = time.Now().Add(-time.Second)
					sut.status.lock.Unlock()

					result := sut.BlockingStatus()

					Expect(result.Enabled).Should(BeFalse())
					Expect(result.AutoEnableInSec).Should(BeNumerically(">=", 1))
				})

				By("enable blocking again", func() {
					sut.EnableBlocking(context.TODO())
				})
			})

			It("should not report an automatic re-enable when blocking is disabled indefinitely", func() {
				By("disable blocking without a duration", func() {
					Expect(sut.DisableBlocking(context.TODO(), 0, []string{})).Should(Succeed())
				})

				By("the status should not report any remaining seconds", func() {
					result := sut.BlockingStatus()

					Expect(result.Enabled).Should(BeFalse())
					Expect(result.AutoEnableInSec).Should(BeZero())
				})

				By("enable blocking again", func() {
					sut.EnableBlocking(context.TODO())
				})
			})
		})
	})

	Describe("Create resolver with wrong parameter", func() {
		When("Wrong blockType is used", func() {
			It("should return error", func() {
				_, err := NewBlockingResolver(ctx, config.Blocking{
					BlockType: "wrong",
				}, systemResolverBootstrap)

				Expect(err).Should(HaveOccurred())
				Expect(err.Error()).Should(ContainSubstring(
					"unknown blockType 'wrong', please use one of: ZeroIP, NxDomain, Refused or specify destination IP address(es)",
				))
			})
		})
		When("strategy is failOnError", func() {
			It("should fail if lists can't be downloaded", func() {
				_, err := NewBlockingResolver(ctx, config.Blocking{
					Denylists:  map[string][]config.BytesSource{"gr1": config.NewBytesSources("wrongPath")},
					Allowlists: map[string][]config.BytesSource{"allowlist": config.NewBytesSources("wrongPath")},
					Loading: config.SourceLoading{
						Init: config.Init{Strategy: config.InitStrategyFailOnError},
					},
					BlockType: "zeroIp",
				}, systemResolverBootstrap)
				Expect(err).Should(HaveOccurred())
			})
		})
	})
})

var _ = Describe("formatBlockReason", func() {
	It("renders the matched group and rule", func() {
		Expect(formatBlockReason(map[string]string{"gr1": "domain1.com"}, "")).
			Should(Equal("BLOCKED (gr1: domain1.com)"))
	})

	It("includes the entry type when given (e.g. CNAME/IP)", func() {
		Expect(formatBlockReason(map[string]string{"ads": "*.docler.com"}, "CNAME")).
			Should(Equal("BLOCKED CNAME (ads: *.docler.com)"))
	})

	It("renders multiple matched groups sorted by group for deterministic output", func() {
		matches := map[string]string{"zeta": "z.com", "alpha": "a.com", "mid": "m.com"}

		// repeat to guard against Go's randomized map iteration order
		for range 20 {
			Expect(formatBlockReason(matches, "")).
				Should(Equal("BLOCKED (alpha: a.com, mid: m.com, zeta: z.com)"))
		}
	})

	DescribeTable("handles empty matches", func(matches map[string]string, typeName, expected string) {
		Expect(formatBlockReason(matches, typeName)).Should(Equal(expected))
	},
		Entry("nil map", map[string]string(nil), "", "BLOCKED"),
		Entry("empty map", map[string]string{}, "", "BLOCKED"),
		Entry("entry type without matches", map[string]string(nil), "IP", "BLOCKED IP"),
	)
})
