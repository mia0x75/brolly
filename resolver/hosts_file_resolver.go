package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mia0x75/brolly/log"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/lists"
	"github.com/mia0x75/brolly/lists/parsers"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
)

const (
	// reduce initial capacity so we don't waste memory if there are less entries than before
	memReleaseFactor = 2
)

type HostsFileEntry = parsers.HostsFileEntry

type HostsFileResolver struct {
	configurable[*config.HostsFile]
	NextResolver
	typed

	hosts      atomic.Pointer[splitHostsFileData]
	loadMu     sync.Mutex
	downloader lists.FileDownloader
}

func NewHostsFileResolver(ctx context.Context,
	cfg config.HostsFile,
	bootstrap *Bootstrap,
) (*HostsFileResolver, error) {
	r := HostsFileResolver{
		configurable: withConfig(&cfg),
		typed:        withType("hosts_file"),

		downloader: lists.NewDownloader(cfg.Loading.Downloads, bootstrap.NewHTTPTransport(), cfg.Loading.ProxyProfiles),
	}

	r.hosts.Store(&splitHostsFileData{})

	err := cfg.Loading.StartPeriodicRefresh(ctx, r.loadSources, func(err error) {
		_, logger := r.log(ctx)
		logger.LogAttrs(ctx, slog.LevelError, "could not load hosts files", slog.Any("error", err))
	})
	if err != nil {
		return nil, fmt.Errorf("failed to start periodic refresh for hosts files: %w", err)
	}

	return &r, nil
}

// LogConfig implements `config.Configurable`.
func (r *HostsFileResolver) LogConfig(logger *slog.Logger) {
	r.cfg.LogConfig(logger)

	logger.Info(fmt.Sprintf("cache entries = %d", r.hosts.Load().len()))
}

func (r *HostsFileResolver) handleReverseDNS(request *model.Request) *model.Response {
	return r.handleReverseDNSData(*r.hosts.Load(), request)
}

func (r *HostsFileResolver) handleReverseDNSData(hosts splitHostsFileData, request *model.Request) *model.Response {
	question := request.Req.Question[0]
	if question.Qtype != dns.TypePTR {
		return nil
	}

	questionIP, err := util.ParseIPFromArpaAddr(question.Name)
	if err != nil {
		// ignore the parse error, and pass the request down the chain
		return nil
	}

	hostNames := r.lookupHostNamesData(hosts, questionIP)
	if len(hostNames) == 0 {
		return nil
	}

	hdr := util.CreateHeader(question, r.cfg.HostsTTL.SecondsU32())
	answers := make([]dns.RR, 0, len(hostNames))

	for _, name := range hostNames {
		ptr := new(dns.PTR)
		ptr.Ptr = dns.Fqdn(name)
		ptr.Hdr = hdr
		answers = append(answers, ptr)
	}

	return model.NewResponseWithAnswers(request, answers, model.ResponseTypeHOSTSFILE, "HOSTS FILE")
}

// lookupHostNames returns the host name and its aliases mapped to the given IP by the
// loaded hosts files, or nil if there is no match. Loopback addresses are skipped when
// FilterLoopback is enabled. Only in-memory data is consulted (no network I/O).
func (r *HostsFileResolver) lookupHostNames(ip net.IP) []string {
	return r.lookupHostNamesData(*r.hosts.Load(), ip)
}

func (r *HostsFileResolver) lookupHostNamesData(hosts splitHostsFileData, ip net.IP) []string {
	if r.cfg.FilterLoopback && ip.IsLoopback() {
		// skip the search: we won't find anything
		return nil
	}

	hostsData := hosts.v4
	if ip.To4() == nil {
		hostsData = hosts.v6
	}

	return slices.Clone(hostsData.reverse[ip.String()])
}

// LookupReverse returns the host names mapped to the given IP by the loaded hosts
// files, consulting only in-memory data (no network I/O). Returns nil if there is no match.
func (r *HostsFileResolver) LookupReverse(ip net.IP) []string {
	return r.lookupHostNames(ip)
}

func (r *HostsFileResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	if !r.IsEnabled() {
		return r.next.Resolve(ctx, request)
	}

	ctx, logger := r.log(ctx)
	hosts := *r.hosts.Load()

	reverseResp := r.handleReverseDNSData(hosts, request)
	if reverseResp != nil {
		return reverseResp, nil
	}

	question := request.Req.Question[0]
	domain := util.ExtractDomain(question)

	response := r.resolveData(hosts, question, domain)
	if response != nil {
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.LogAttrs(
				ctx,
				slog.LevelDebug,
				"returning hosts file entry",
				slog.Any(logFieldAnswer, util.LogAnswer(response)),
				slog.Any(logFieldDomain, util.Obfuscated(domain)),
			)
		}

		return model.NewResponseWithAnswers(request, response, model.ResponseTypeHOSTSFILE, "HOSTS FILE"), nil
	}
	if hosts.hasName(domain) {
		request.HasLocalRecords = true
	}

	logger.LogAttrs(ctx, log.LevelTrace, "go to next resolver", slog.Any("next_resolver", Name(r.next)))

	return r.next.Resolve(ctx, request)
}

func (r *HostsFileResolver) resolveData(hosts splitHostsFileData, question dns.Question, domain string) []dns.RR {
	ip := hosts.getIP(dns.Type(question.Qtype), domain)
	if ip == nil {
		return nil
	}

	rr, _ := util.CreateAnswerFromQuestion(question, ip, r.cfg.HostsTTL.SecondsU32())

	return []dns.RR{rr}
}

func (r *HostsFileResolver) loadSources(ctx context.Context) error {
	r.loadMu.Lock()
	defer r.loadMu.Unlock()

	if !r.IsEnabled() {
		return nil
	}

	ctx, logger := r.log(ctx)

	logger.DebugContext(ctx, "loading hosts files")

	newHosts := newSplitHostsDataWithSameCapacity(*r.hosts.Load())
	type sourceEntry struct {
		entry *HostsFileEntry
		index int
	}
	read := func(i int, source config.BytesSource, entries chan<- sourceEntry) error {
		locInfo := fmt.Sprintf("item #%d", i)

		opener, err := lists.NewSourceOpener(locInfo, source, r.downloader)
		if err != nil {
			return fmt.Errorf("failed to create source opener for %s: %w", locInfo, err)
		}

		if err := r.parseFile(ctx, opener, func(entry *HostsFileEntry) error {
			select {
			case entries <- sourceEntry{entry: entry, index: i}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}); err != nil {
			return fmt.Errorf("error parsing %s: %w", opener, err)
		}

		return nil
	}
	primary4, aliases4 := make(map[string]int), make(map[string]int)
	primary6, aliases6 := make(map[string]int), make(map[string]int)
	err := lists.LoadSources(ctx, r.cfg.Sources, lists.NewSourceLoader(r.cfg.Loading.Concurrency), read,
		func(source sourceEntry) {
			entry := source.entry
			hosts, primary, aliases := newHosts.v4, primary4, aliases4
			if entry.IP.To4() == nil {
				hosts, primary, aliases = newHosts.v6, primary6, aliases6
			}
			setSourceHost(hosts.hosts, primary, entry.Name, entry.IP, source.index)
			for _, alias := range entry.Aliases {
				setSourceHost(hosts.aliases, aliases, alias, entry.IP, source.index)
			}
		})
	if err != nil {
		return fmt.Errorf("failed to load hosts file sources: %w", err)
	}

	newHosts.v4.indexReverse()
	newHosts.v6.indexReverse()
	newHosts.indexLocalNames()
	// Published snapshots are immutable so lookups can continue during refresh.
	r.hosts.Store(&newHosts)

	return nil
}

func setSourceHost(hosts map[string]net.IP, priorities map[string]int, name string, ip net.IP, source int) {
	name = strings.ToLower(name)
	if source >= priorities[name] {
		hosts[name], priorities[name] = ip, source
	}
}

func (r *HostsFileResolver) parseFile(
	ctx context.Context, opener lists.SourceOpener, add func(*HostsFileEntry) error,
) error {
	reader, err := opener.Open(ctx)
	if err != nil {
		return fmt.Errorf("failed to open hosts file source %s: %w", opener, err)
	}
	defer reader.Close()

	parseErrors, validEntries := 0, 0
	p := parsers.AllowErrors(parsers.HostsFile(reader), r.cfg.Loading.MaxErrorsPerSource)
	p.OnErr(func(err error) {
		parseErrors++
		_, logger := r.log(ctx)

		logger.WarnContext(ctx, fmt.Sprintf("error parsing %s: %s, trying to continue", opener, err))
	})

	err = parsers.ForEach[*HostsFileEntry](ctx, p, func(entry *HostsFileEntry) error {
		validEntries++
		if len(entry.Interface) != 0 {
			// Ignore entries with a specific interface: we don't restrict what clients/interfaces we serve entries to,
			// so this avoids returning entries that can't be accessed by the client.
			return nil
		}

		// Ignore loopback, if so configured
		if r.cfg.FilterLoopback && (entry.IP.IsLoopback() || strings.EqualFold(entry.Name, localhostName)) {
			return nil
		}

		return add(entry)
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if parseErrors > 0 && validEntries == 0 {
		return fmt.Errorf("hosts source %s has %d parse errors and no valid entries", opener, parseErrors)
	}

	return lists.CommitSource(reader)
}

// Store hosts file data separately for each address family.
type splitHostsFileData struct {
	v4         hostsFileData
	v6         hostsFileData
	localNames map[string]struct{}
}

func newSplitHostsDataWithSameCapacity(other splitHostsFileData) splitHostsFileData {
	return splitHostsFileData{
		v4: newHostsDataWithSameCapacity(other.v4),
		v6: newHostsDataWithSameCapacity(other.v6),
	}
}

func (d splitHostsFileData) isEmpty() bool {
	return d.len() == 0
}

func (d splitHostsFileData) len() int {
	return d.v4.len() + d.v6.len()
}

func (d splitHostsFileData) getIP(qType dns.Type, domain string) net.IP {
	switch uint16(qType) {
	case dns.TypeA:
		return d.v4.getIP(domain)
	case dns.TypeAAAA:
		return d.v6.getIP(domain)
	}

	return nil
}

func (d splitHostsFileData) hasName(domain string) bool {
	_, found := d.localNames[domain]

	return found
}

func (d *splitHostsFileData) indexLocalNames() {
	d.localNames = make(map[string]struct{}, d.len())
	for _, hosts := range []hostsFileData{d.v4, d.v6} {
		for name, ip := range hosts.hosts {
			addNameAndAncestors(d.localNames, name)
			if reverse, err := dns.ReverseAddr(ip.String()); err == nil {
				if _, found := locallyServedReverseZone(reverse); found {
					addNameAndAncestors(d.localNames, reverse)
				}
			}
		}
		for name := range hosts.aliases {
			addNameAndAncestors(d.localNames, name)
		}
	}
}

func (d splitHostsFileData) add(entry *parsers.HostsFileEntry) {
	if entry.IP.To4() != nil {
		d.v4.add(entry)
	} else {
		d.v6.add(entry)
	}
}

type hostsFileData struct {
	hosts   map[string]net.IP
	aliases map[string]net.IP
	reverse map[string][]string
}

func newHostsDataWithSameCapacity(other hostsFileData) hostsFileData {
	return hostsFileData{
		hosts:   make(map[string]net.IP, len(other.hosts)/memReleaseFactor),
		aliases: make(map[string]net.IP, len(other.aliases)/memReleaseFactor),
	}
}

func (d hostsFileData) len() int {
	return len(d.hosts) + len(d.aliases)
}

func (d hostsFileData) getIP(hostname string) net.IP {
	if ip, ok := d.hosts[hostname]; ok {
		return ip
	}

	if ip, ok := d.aliases[hostname]; ok {
		return ip
	}

	return nil
}

func (d hostsFileData) add(entry *parsers.HostsFileEntry) {
	// queries are looked up by their lower case name
	name := strings.ToLower(entry.Name)
	for _, alias := range entry.Aliases {
		d.aliases[strings.ToLower(alias)] = entry.IP
	}

	d.hosts[name] = entry.IP
}

func (d *hostsFileData) indexReverse() {
	d.reverse = make(map[string][]string, len(d.hosts))
	for name, ip := range d.hosts {
		key := ip.String()
		d.reverse[key] = append(d.reverse[key], name)
	}
	for name, ip := range d.aliases {
		// Primary names take precedence in forward lookups, including over later aliases.
		if _, primary := d.hosts[name]; !primary {
			key := ip.String()
			d.reverse[key] = append(d.reverse[key], name)
		}
	}
	for _, names := range d.reverse {
		slices.Sort(names)
	}
}
