package resolver

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	. "github.com/mia0x75/brolly/helpertest"
	"github.com/mia0x75/brolly/lists"
	"github.com/mia0x75/brolly/log"
	. "github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type hostsRefreshDownloader func(context.Context, string) (io.ReadCloser, error)

const hostsSourceBufferCap = 1000

func (d hostsRefreshDownloader) DownloadFile(ctx context.Context, source string) (io.ReadCloser, error) {
	return d(ctx, source)
}

type cancelHostsReader struct {
	io.Reader

	cancel context.CancelFunc
}

type hostsStagedReader struct {
	io.ReadCloser

	committed bool
}

func (r *hostsStagedReader) Commit() error {
	r.committed = true

	return nil
}

func (r cancelHostsReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()

	return n, err
}

func TestHostsParseCancellationWithFullBuffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		downloader := hostsRefreshDownloader(func(context.Context, string) (io.ReadCloser, error) {
			return io.NopCloser(cancelHostsReader{
				Reader: strings.NewReader("192.0.2.1 new.example\n"), cancel: cancel,
			}), nil
		})
		opener, err := lists.NewSourceOpener("test", config.BytesSource{
			Type: config.BytesSourceTypeHttp, From: "https://lists.example/hosts",
		}, downloader)
		require.NoError(t, err)
		entries := make(chan *HostsFileEntry, hostsSourceBufferCap)
		for range cap(entries) {
			entries <- &HostsFileEntry{}
		}
		done := make(chan error, 1)
		r := &HostsFileResolver{configurable: withConfig(&config.HostsFile{})}
		go func() {
			done <- r.parseFile(ctx, opener, func(entry *HostsFileEntry) error {
				select {
				case entries <- entry:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
		synctest.Wait()
		select {
		case err = <-done:
		default:
			<-entries
			err = <-done
			t.Error("canceled hosts producer remained blocked on a full buffer without a consumer")
		}
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestHostsRefreshAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfg := config.HostsFile{Sources: config.NewBytesSources("https://lists.example/hosts")}
		r := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
		r.hosts.Store(&splitHostsFileData{})
		calls := 0
		r.downloader = hostsRefreshDownloader(func(context.Context, string) (io.ReadCloser, error) {
			calls++
			if calls == 2 {
				return io.NopCloser(cancelHostsReader{
					Reader: strings.NewReader("192.0.2.1 discarded.example\n"), cancel: cancel,
				}), nil
			}

			return io.NopCloser(strings.NewReader(fmt.Sprintf("192.0.2.1 version%d.example\n", calls))), nil
		})
		require.NoError(t, r.loadSources(t.Context()))
		require.ErrorIs(t, r.loadSources(ctx), context.Canceled)
		require.Equal(t, net.ParseIP("192.0.2.1"), r.hosts.Load().getIP(A, "version1.example"))
		require.Nil(t, r.hosts.Load().getIP(A, "discarded.example"))
		require.NoError(t, r.loadSources(t.Context()))
		require.Equal(t, net.ParseIP("192.0.2.1"), r.hosts.Load().getIP(A, "version3.example"))
		require.Nil(t, r.hosts.Load().getIP(A, "version1.example"))
	})
}

func TestHostsReverseNamesMergePolicyAcrossRefresh(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ip    string
		order []uint
		want  []string
	}{
		{name: "all IPv4 names", ip: "192.0.2.10", want: []string{"alpha", "beta", "shared", "zeta"}},
		{name: "all IPv6 names", ip: "2001:db8::10", want: []string{"alpha", "beta", "shared", "zeta"}},
		{name: "ordered name", ip: "192.0.2.10", order: []uint{9, 2, 1}, want: []string{"beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.HostsFile{Sources: []config.BytesSource{{
				Type: config.BytesSourceTypeText,
				From: tc.ip + " zeta shared\n" + tc.ip + " alpha beta shared\n192.0.2.99 unrelated\n",
			}}}
			hosts := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
			hosts.hosts.Store(&splitHostsFileData{})
			client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{SingleNameOrder: tc.order},
				defaultUpstreamsConfig, nil, hosts)
			require.NoError(t, err)
			blocking := &BlockingResolver{
				status: &status{}, clientGroups: newClientGroupsIndex(config.Blocking{
					ClientGroupsBlock: map[string][]string{"alpha": {"one"}, "beta": {"two"}, "zeta": {"three"}},
				}),
			}
			for range 64 {
				require.NoError(t, hosts.loadSources(t.Context()))
				request := &Request{ClientIP: net.ParseIP(tc.ip)}
				request.ClientNames = client.getClientNames(t.Context(), request)
				require.Equal(t, tc.want, request.ClientNames)
				groups, _ := blocking.groupsToCheckForClient(t.Context(), request)
				if len(tc.order) == 0 {
					require.Equal(t, []string{"one", "three", "two"}, groups)
					reverse, err := dns.ReverseAddr(tc.ip)
					require.NoError(t, err)
					ptr := hosts.handleReverseDNS(newRequest(reverse, PTR))
					require.Len(t, ptr.Res.Answer, len(tc.want))
					for i, rr := range ptr.Res.Answer {
						require.Equal(t, tc.want[i]+".", rr.(*dns.PTR).Ptr)
					}
				} else {
					require.Equal(t, []string{"two"}, groups)
				}
			}
		})
	}
}

func TestHostsFileMarksKnownNamesAndAncestorsBeforeNextResolver(t *testing.T) {
	for _, name := range []string{"nas.home.arpa.", "home.arpa."} {
		t.Run(name, func(t *testing.T) {
			cfg := config.HostsFile{Sources: config.NewBytesSources("inline")}
			r := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
			data := splitHostsFileData{v4: hostsFileData{
				hosts:   map[string]net.IP{"nas.home.arpa": net.ParseIP("192.168.178.5")},
				aliases: map[string]net.IP{},
			}}
			data.v4.indexReverse()
			data.indexLocalNames()
			r.hosts.Store(&data)
			seen := false
			next := &mockResolver{ResolveFn: func(_ context.Context, request *Request) (*Response, error) {
				seen = request.HasLocalRecords

				return &Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
			}}
			next.On("Resolve", mock.Anything).Return(nil, nil)
			r.Next(next)

			_, _ = r.Resolve(t.Context(), newRequest(name, AAAA))
			require.True(t, seen, "hosts file must mark a known name and its ancestors before the next resolver runs")
		})
	}
}

func TestHostsReverseNamesFollowForwardMappings(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		want         []string
	}{
		{name: "replaced primary", source: "192.0.2.10 old alias1\n192.0.2.11 old alias2\n", want: []string{"alias1"}},
		{name: "same primary and address", source: "192.0.2.10 old alias1\n192.0.2.10 old alias2\n", want: []string{"alias1", "alias2", "old"}},
		{name: "replaced alias", source: "192.0.2.10 first shared\n192.0.2.11 second shared\n", want: []string{"first"}},
		{name: "primary takes precedence", source: "192.0.2.10 first shared\n192.0.2.11 shared\n", want: []string{"first"}},
		{name: "later alias cannot replace primary", source: "192.0.2.11 shared\n192.0.2.10 first shared\n", want: []string{"first"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.HostsFile{Sources: []config.BytesSource{{Type: config.BytesSourceTypeText, From: tc.source}}}
			hosts := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
			hosts.hosts.Store(&splitHostsFileData{})
			require.NoError(t, hosts.loadSources(t.Context()))
			require.Equal(t, tc.want, hosts.LookupReverse(net.ParseIP("192.0.2.10")))
			for _, name := range tc.want {
				require.Equal(t, net.ParseIP("192.0.2.10"), hosts.hosts.Load().getIP(A, name))
			}
			names := hosts.LookupReverse(net.IPv4(192, 0, 2, 10).To4())
			require.Equal(t, tc.want, names)
			names[0] = "changed"
			require.Equal(t, tc.want, hosts.LookupReverse(net.ParseIP("192.0.2.10")))
		})
	}
}

func TestClientNamesFollowHostsRefresh(t *testing.T) {
	cfg := config.HostsFile{Sources: []config.BytesSource{{Type: config.BytesSourceTypeText}}}
	hosts := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
	hosts.hosts.Store(&splitHostsFileData{})
	client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil, hosts)
	require.NoError(t, err)
	for _, name := range []string{"", "old.example", "new.example", ""} {
		cfg.Sources[0].From = "# removed\n"
		want := []string{"192.0.2.10"}
		if name != "" {
			cfg.Sources[0].From = "192.0.2.10 " + name + "\n"
			want = []string{name}
		}
		require.NoError(t, hosts.loadSources(t.Context()))
		require.Equal(t, want, client.getClientNames(t.Context(), &Request{ClientIP: net.ParseIP("192.0.2.10")}))
	}
}

func BenchmarkHostsReverseLookup(b *testing.B) {
	for _, size := range []int{32, 10_000, 100_000} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			d := newSplitHostsDataWithSameCapacity(splitHostsFileData{})
			for i := range size {
				d.add(&HostsFileEntry{
					IP:   net.IPv4(192, byte(i>>16), byte(i>>8), byte(i)),
					Name: fmt.Sprintf("host%d.example", i), Aliases: []string{fmt.Sprintf("alias%d.example", i)},
				})
			}
			d.v4.indexReverse()
			r := &HostsFileResolver{configurable: withConfig(&config.HostsFile{})}
			r.hosts.Store(&d)
			for _, ip := range []net.IP{net.ParseIP("192.0.0.0"), net.ParseIP("198.51.100.1")} {
				b.Run(ip.String(), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						r.LookupReverse(ip)
					}
				})
			}
		})
	}
}

func TestHostsRefreshRejectsMalformedEmptySource(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		cancel    bool
		wantError bool
		wantName  string
	}{
		{name: "malformed HTML", body: "<html>\n<body>download failed</body>\n</html>\n", wantError: true, wantName: "previous"},
		{name: "clean empty"},
		{name: "only comments", body: "# no hosts\n\n"},
		{name: "filtered loopback", body: "127.0.0.1 localhost\n"},
		{name: "filtered valid with error", body: "<html>\n127.0.0.1 localhost\n"},
		{name: "filtered interface", body: "fe80::1%test scoped\n"},
		{name: "partially valid", body: "<html>\n192.0.2.10 current\n", wantName: "current"},
		{name: "canceled partially valid", body: "192.0.2.10 discarded\n<html>\n", cancel: true, wantError: true, wantName: "previous"},
		{name: "canceled empty", cancel: true, wantError: true, wantName: "previous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cfg := config.HostsFile{
				Sources: config.NewBytesSources("https://lists.example/hosts"), FilterLoopback: true,
				Loading: config.SourceLoading{MaxErrorsPerSource: 5},
			}
			r := &HostsFileResolver{configurable: withConfig(&cfg), typed: withType("hosts_file")}
			r.hosts.Store(&splitHostsFileData{})
			var downloads []*hostsStagedReader
			r.downloader = hostsRefreshDownloader(func(context.Context, string) (io.ReadCloser, error) {
				var body io.Reader = strings.NewReader("192.0.2.10 previous\n")
				if len(downloads) == 1 {
					body = strings.NewReader(tc.body)
					if tc.cancel {
						body = cancelHostsReader{Reader: body, cancel: cancel}
					}
				}
				reader := &hostsStagedReader{ReadCloser: io.NopCloser(body)}
				downloads = append(downloads, reader)

				return reader, nil
			})
			require.NoError(t, r.loadSources(t.Context()))
			require.True(t, downloads[0].committed)
			err := r.loadSources(ctx)
			if tc.wantError {
				require.Error(t, err)
				if tc.cancel {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorContains(t, err, "no valid entries")
				}
				require.False(t, downloads[1].committed, "invalid or canceled downloads must not replace the cached source")
			} else {
				require.NoError(t, err)
				require.True(t, downloads[1].committed)
			}
			if tc.wantName == "" {
				require.True(t, r.hosts.Load().isEmpty())
			} else {
				require.Equal(t, []string{tc.wantName}, r.LookupReverse(net.ParseIP("192.0.2.10")))
			}
			require.NoError(t, r.loadSources(t.Context()))
			require.True(t, downloads[2].committed)
			require.Equal(t, []string{"previous"}, r.LookupReverse(net.ParseIP("192.0.2.10")))
		})
	}
}

var _ = Describe("HostsFileResolver", func() {
	var (
		TTL = uint32(time.Now().Second())

		sut       *HostsFileResolver
		sutConfig config.HostsFile
		m         *mockResolver
		tmpDir    *TmpFolder
		tmpFile   *TmpFile
		err       error
		resp      *Response

		ctx      context.Context
		cancelFn context.CancelFunc
	)

	Describe("Type", func() {
		It("follows conventions", func() {
			expectValidResolverType(sut)
		})
	})

	BeforeEach(func() {
		ctx, cancelFn = context.WithCancel(context.Background())
		DeferCleanup(cancelFn)

		tmpDir = NewTmpFolder("HostsFileResolver")
		tmpFile = writeHostFile(tmpDir)

		sutConfig = config.HostsFile{
			Sources:        config.NewBytesSources(tmpFile.Path),
			HostsTTL:       config.Duration(time.Duration(TTL) * time.Second),
			FilterLoopback: true,
			Loading: config.SourceLoading{
				RefreshPeriod:      -1,
				MaxErrorsPerSource: 5,
			},
		}
	})

	JustBeforeEach(func() {
		sut, err = NewHostsFileResolver(ctx, sutConfig, systemResolverBootstrap)
		Expect(err).Should(Succeed())

		m = &mockResolver{}
		m.On("Resolve", mock.Anything).Return(&Response{Res: new(dns.Msg)}, nil)
		sut.Next(m)
	})

	Describe("IsEnabled", func() {
		It("is true", func() {
			Expect(sut.IsEnabled()).Should(BeTrue())
		})
	})

	Describe("LogConfig", func() {
		It("should log something", func() {
			logger, hook := log.NewMockLogger()

			sut.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})

	Describe("Using hosts file", func() {
		When("Hosts file cannot be located", func() {
			BeforeEach(func() {
				sutConfig = config.HostsFile{
					Sources:  config.NewBytesSources("/this/file/does/not/exist"),
					HostsTTL: config.Duration(time.Duration(TTL) * time.Second),
				}
			})
			It("should not parse any hosts", func() {
				Expect(sut.cfg.Sources).ShouldNot(BeEmpty())
				Expect(sut.hosts.Load().v4.hosts).Should(BeEmpty())
				Expect(sut.hosts.Load().v6.hosts).Should(BeEmpty())
				Expect(sut.hosts.Load().v4.aliases).Should(BeEmpty())
				Expect(sut.hosts.Load().v6.aliases).Should(BeEmpty())
				Expect(sut.hosts.Load().isEmpty()).Should(BeTrue())
			})
			It("should go to next resolver on query", func() {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				m.AssertExpectations(GinkgoT())
			})
		})

		When("Hosts file is not set", func() {
			BeforeEach(func() {
				sutConfig.Deprecated.Filepath = new(config.BytesSource)
				sutConfig.Sources = make([]config.BytesSource, 0)
			})
			JustBeforeEach(func() {
				err = sut.loadSources(ctx)
				Expect(err).Should(Succeed())
			})
			It("should go to next resolver on query", func() {
				Expect(sut.Resolve(ctx, newRequest("example.com.", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeRESOLVED),
							HaveReturnCode(dns.RcodeSuccess),
						),
					)
				m.AssertExpectations(GinkgoT())
			})
		})

		When("Hosts file can be located", func() {
			It("should parse it successfully", func() {
				Expect(sut).ShouldNot(BeNil())
				Expect(sut.hosts.Load().v4.hosts).Should(HaveLen(5))
				Expect(sut.hosts.Load().v6.hosts).Should(HaveLen(2))
				Expect(sut.hosts.Load().v4.aliases).Should(HaveLen(4))
				Expect(sut.hosts.Load().v6.aliases).Should(HaveLen(2))
			})

			When("filterLoopback is false", func() {
				BeforeEach(func() {
					sutConfig.FilterLoopback = false
				})

				It("should parse it successfully", func() {
					Expect(sut).ShouldNot(BeNil())
					Expect(sut.hosts.Load().v4.hosts).Should(HaveLen(7))
					Expect(sut.hosts.Load().v6.hosts).Should(HaveLen(3))
					Expect(sut.hosts.Load().v4.aliases).Should(HaveLen(5))
					Expect(sut.hosts.Load().v6.aliases).Should(HaveLen(2))
				})
			})
		})

		When("names carry a root dot or need IDNA mapping", func() {
			BeforeEach(func() {
				tmpFile = tmpDir.CreateStringFile("hosts-root-dot.txt",
					"10.0.0.5 rootdot.example.de. münchen.example.de.",
				)

				sutConfig.Sources = config.NewBytesSources(tmpFile.Path)
			})

			It("resolves them the way clients query them", func() {
				for _, name := range []string{"rootdot.example.de.", "xn--mnchen-3ya.example.de."} {
					Expect(sut.Resolve(ctx, newRequest(name, A))).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeHOSTSFILE),
								HaveReturnCode(dns.RcodeSuccess),
								BeDNSRecord(name, A, "10.0.0.5"),
							), name,
						)
				}
			})
		})

		When("names are written with upper case letters", func() {
			BeforeEach(func() {
				tmpFile = tmpDir.CreateStringFile("hosts-mixed-case.txt",
					"10.0.0.6 NAS.Home.lan Files.HOME.lan",
					"10.0.0.7 LocalHost",
				)

				sutConfig.Sources = config.NewBytesSources(tmpFile.Path)
			})

			It("resolves them case insensitively", func() {
				for _, name := range []string{"nas.home.lan.", "NAS.home.LAN.", "files.home.lan."} {
					Expect(sut.Resolve(ctx, newRequest(name, A))).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeHOSTSFILE),
								HaveReturnCode(dns.RcodeSuccess),
								BeDNSRecord(name, A, "10.0.0.6"),
							), name,
						)
				}
			})

			It("still filters the loopback name", func() {
				Expect(sut.hosts.Load().v4.hosts).ShouldNot(HaveKey("localhost"))
				Expect(sut.hosts.Load().v4.hosts).ShouldNot(HaveKey("LocalHost"))
			})
		})

		When("Hosts file has too many errors", func() {
			BeforeEach(func() {
				tmpFile = tmpDir.CreateStringFile("hosts-too-many-errors.txt",
					"invalidip localhost",
					"127.0.0.1 localhost", // ok
					"127.0.0.1 # no host",
					"127.0.0.1 invalidhost!",
					"a.b.c.d localhost",
					"127.0.0.x localhost",
					"256.0.0.1 localhost",
				)

				sutConfig.Sources = config.NewBytesSources(tmpFile.Path)
			})

			It("should not be used", func() {
				Expect(sut).ShouldNot(BeNil())
				Expect(sut.cfg.Sources).ShouldNot(BeEmpty())
				Expect(sut.hosts.Load().v4.hosts).Should(BeEmpty())
				Expect(sut.hosts.Load().v6.hosts).Should(BeEmpty())
				Expect(sut.hosts.Load().v4.aliases).Should(BeEmpty())
				Expect(sut.hosts.Load().v6.aliases).Should(BeEmpty())
			})
		})

		When("IPv4 mapping is defined for a host", func() {
			It("defined ipv4 query should be resolved", func() {
				Expect(sut.Resolve(ctx, newRequest("ipv4host.", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeHOSTSFILE),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("ipv4host.", A, "192.168.2.1"),
							HaveTTL(BeNumerically("==", TTL)),
						),
					)
			})
			It("defined ipv4 query for alias should be resolved", func() {
				Expect(sut.Resolve(ctx, newRequest("router2.", A))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeHOSTSFILE),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("router2.", A, "10.0.0.1"),
							HaveTTL(BeNumerically("==", TTL)),
						),
					)
			})
			It("ipv4 query should return NOERROR and empty result", func() {
				Expect(sut.Resolve(ctx, newRequest("does.not.exist.", A))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveReturnCode(dns.RcodeSuccess),
							HaveResponseType(ResponseTypeRESOLVED),
						),
					)
			})
		})

		When("IPv6 mapping is defined for a host", func() {
			It("defined ipv6 query should be resolved", func() {
				Expect(sut.Resolve(ctx, newRequest("ipv6host.", AAAA))).
					Should(
						SatisfyAll(
							HaveResponseType(ResponseTypeHOSTSFILE),
							HaveReturnCode(dns.RcodeSuccess),
							BeDNSRecord("ipv6host.", AAAA, "faaf:faaf:faaf:faaf::1"),
							HaveTTL(BeNumerically("==", TTL)),
						),
					)
			})
			It("ipv6 query should return NOERROR and empty result", func() {
				Expect(sut.Resolve(ctx, newRequest("does.not.exist.", AAAA))).
					Should(
						SatisfyAll(
							HaveNoAnswer(),
							HaveReturnCode(dns.RcodeSuccess),
							HaveResponseType(ResponseTypeRESOLVED),
						),
					)
			})
		})

		When("the domain is not known", func() {
			It("calls the next resolver", func() {
				resp, err = sut.Resolve(ctx, newRequest("not-in-hostsfile.tld.", A))
				Expect(err).Should(Succeed())
				Expect(resp).ShouldNot(HaveResponseType(ResponseTypeHOSTSFILE))
				m.AssertExpectations(GinkgoT())
			})
		})

		When("the question type is not handled", func() {
			It("calls the next resolver", func() {
				resp, err = sut.Resolve(ctx, newRequest("localhost.", MX))
				Expect(err).Should(Succeed())
				Expect(resp).ShouldNot(HaveResponseType(ResponseTypeHOSTSFILE))
				m.AssertExpectations(GinkgoT())
			})
		})

		When("Reverse DNS request is received", func() {
			It("should resolve the defined domain name", func() {
				By("ipv4 with one hostname", func() {
					Expect(sut.Resolve(ctx, newRequest("2.0.0.10.in-addr.arpa.", PTR))).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeHOSTSFILE),
								HaveReturnCode(dns.RcodeSuccess),
								BeDNSRecord("2.0.0.10.in-addr.arpa.", PTR, "router3."),
								HaveTTL(BeNumerically("==", TTL)),
							),
						)
				})
				By("ipv4 with aliases", func() {
					Expect(sut.Resolve(ctx, newRequest("1.0.0.10.in-addr.arpa.", PTR))).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeHOSTSFILE),
								HaveReturnCode(dns.RcodeSuccess),
								WithTransform(ToAnswer, ContainElements(
									BeDNSRecord("1.0.0.10.in-addr.arpa.", PTR, "router0."),
									BeDNSRecord("1.0.0.10.in-addr.arpa.", PTR, "router1."),
									BeDNSRecord("1.0.0.10.in-addr.arpa.", PTR, "router2."),
								)),
							),
						)
				})
				By("ipv6", func() {
					Expect(sut.Resolve(ctx,
						newRequest("1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.f.a.a.f.f.a.a.f.f.a.a.f.f.a.a.f.ip6.arpa.", PTR)),
					).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeHOSTSFILE),
								HaveReturnCode(dns.RcodeSuccess),
								WithTransform(ToAnswer, ContainElements(
									BeDNSRecord("1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.f.a.a.f.f.a.a.f.f.a.a.f.f.a.a.f.ip6.arpa.",
										PTR, "ipv6host."),
									BeDNSRecord("1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.f.a.a.f.f.a.a.f.f.a.a.f.f.a.a.f.ip6.arpa.",
										PTR, "ipv6host.local.lan."),
								)),
							),
						)
				})
			})

			It("should ignore invalid PTR", func() {
				resp, err = sut.Resolve(ctx, newRequest("2.0.0.10.in-addr.fail.arpa.", PTR))
				Expect(err).Should(Succeed())
				Expect(resp).ShouldNot(HaveResponseType(ResponseTypeHOSTSFILE))
				m.AssertExpectations(GinkgoT())
			})

			When("filterLoopback is true", func() {
				It("calls the next resolver", func() {
					resp, err = sut.Resolve(ctx, newRequest("1.0.0.127.in-addr.arpa.", PTR))
					Expect(err).Should(Succeed())
					Expect(resp).ShouldNot(HaveResponseType(ResponseTypeHOSTSFILE))
					m.AssertExpectations(GinkgoT())
				})
			})

			When("the IP is not known", func() {
				It("calls the next resolver", func() {
					resp, err = sut.Resolve(ctx, newRequest("255.255.255.255.in-addr.arpa.", PTR))
					Expect(err).Should(Succeed())
					Expect(resp).ShouldNot(HaveResponseType(ResponseTypeHOSTSFILE))
					m.AssertExpectations(GinkgoT())
				})
			})

			When("filterLoopback is false", func() {
				BeforeEach(func() {
					sutConfig.FilterLoopback = false
				})

				It("resolve the defined domain name", func() {
					Expect(sut.Resolve(ctx, newRequest("1.1.0.127.in-addr.arpa.", PTR))).
						Should(
							SatisfyAll(
								HaveResponseType(ResponseTypeHOSTSFILE),
								HaveReturnCode(dns.RcodeSuccess),
								WithTransform(ToAnswer, ContainElements(
									BeDNSRecord("1.1.0.127.in-addr.arpa.", PTR, "localhost2."),
									BeDNSRecord("1.1.0.127.in-addr.arpa.", PTR, "localhost2.local.lan."),
								)),
							),
						)
				})
			})
		})
	})

	Describe("Refreshing hosts", func() {
		It("keeps lookups available while loading new snapshots", func() {
			var workers sync.WaitGroup
			start := make(chan struct{})
			logger, _ := log.NewMockLogger()

			for range 2 {
				workers.Go(func() {
					defer GinkgoRecover()
					<-start
					for range 20 {
						Expect(sut.loadSources(ctx)).Should(Succeed())
					}
				})
			}
			for range 4 {
				workers.Go(func() {
					defer GinkgoRecover()
					<-start
					for range 100 {
						Expect(sut.Resolve(ctx, newRequest("ipv4host.", A))).Should(
							BeDNSRecord("ipv4host.", A, "192.168.2.1"),
						)
						Expect(sut.Resolve(ctx, newRequest("ipv6host.", AAAA))).Should(
							BeDNSRecord("ipv6host.", AAAA, "faaf:faaf:faaf:faaf::1"),
						)
						Expect(sut.LookupReverse(net.ParseIP("10.0.0.1"))).Should(
							ConsistOf("router0", "router1", "router2"),
						)
						sut.LogConfig(logger)
					}
				})
			}
			close(start)
			workers.Wait()
		})
	})

	Describe("LookupReverse", func() {
		It("returns the hostname and its aliases for a known IPv4 address", func() {
			Expect(sut.LookupReverse(net.ParseIP("10.0.0.1"))).
				Should(ConsistOf("router0", "router1", "router2"))
		})

		It("returns the hostname and its aliases for a known IPv6 address", func() {
			Expect(sut.LookupReverse(net.ParseIP("faaf:faaf:faaf:faaf::1"))).
				Should(ConsistOf("ipv6host", "ipv6host.local.lan"))
		})

		It("returns nil for an unknown IP", func() {
			Expect(sut.LookupReverse(net.ParseIP("8.8.8.8"))).Should(BeNil())
		})

		When("filterLoopback is true", func() {
			It("returns nil for a loopback IP", func() {
				Expect(sut.LookupReverse(net.ParseIP("127.0.0.1"))).Should(BeNil())
			})
		})
	})

	Describe("Delegating to next resolver", func() {
		When("no hosts file is provided", func() {
			It("should delegate to next resolver", func() {
				_, err = sut.Resolve(ctx, newRequest("example.com.", A))
				Expect(err).Should(Succeed())
				// delegate was executed
				m.AssertExpectations(GinkgoT())
			})
		})
	})
})

func writeHostFile(tmpDir *TmpFolder) *TmpFile {
	return tmpDir.CreateStringFile("hosts.txt",
		"# Random comment",
		"127.0.0.1               localhost",
		"127.0.1.1               localhost2  localhost2.local.lan",
		"::1                     localhost",
		"# Two empty lines to follow",
		"",
		"",
		"faaf:faaf:faaf:faaf::1  ipv6host    ipv6host.local.lan",
		"192.168.2.1             ipv4host    ipv4host.local.lan",
		"faaf:faaf:faaf:faaf::2  dualhost    dualhost.local.lan",
		"192.168.2.2             dualhost    dualhost.local.lan",
		"10.0.0.1                router0 router1 router2",
		"10.0.0.2                router3     # Another comment",
		"10.0.0.3                router4#comment without a space",
		"10.0.0.4                            # Invalid entry",
		"300.300.300.300         invalid4    # Invalid IPv4",
		"abcd:efgh:ijkl::1       invalid6    # Invalid IPv6",
		"1.2.3.4                 localhost", // localhost name but not localhost IP

		// from https://raw.githubusercontent.com/StevenBlack/hosts/master/hosts
		"fe80::1%lo0             localhost", // interface name
	)
}
