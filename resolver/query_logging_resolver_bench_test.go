package resolver

import (
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func BenchmarkQueryLogEntryAnswers(b *testing.B) {
	privacy := util.LogPrivacy.Load()
	b.Cleanup(func() { util.LogPrivacy.Store(privacy) })
	request := newRequestWithClient("answer.test.", dns.Type(dns.TypeA), "192.0.2.1", "device")
	response := &model.Response{RType: model.ResponseTypeRESOLVED, Res: &dns.Msg{Answer: []dns.RR{
		&dns.A{A: net.ParseIP("192.0.2.10")},
		&dns.A{A: net.ParseIP("192.0.2.20")},
	}}}
	start := time.Now()
	for _, mode := range []struct {
		name string
		kind config.QueryLogType
	}{
		{name: "sqlite", kind: config.QueryLogTypeSqlite},
		{name: "console", kind: config.QueryLogTypeConsole},
	} {
		b.Run(mode.name, func(b *testing.B) {
			cfg, err := config.WithDefaults[config.QueryLog]()
			require.NoError(b, err)
			cfg.Type = mode.kind
			r := &QueryLoggingResolver{configurable: withConfig(&cfg)}
			for _, setting := range []struct {
				name    string
				privacy bool
			}{
				{name: "privacy_disabled"},
				{name: "privacy_enabled", privacy: true},
			} {
				b.Run(setting.name, func(b *testing.B) {
					util.LogPrivacy.Store(setting.privacy)
					b.ReportAllocs()
					for b.Loop() {
						r.createLogEntry(request, response, start, 1, mode.kind == config.QueryLogTypeConsole)
					}
				})
			}
		})
	}
}
