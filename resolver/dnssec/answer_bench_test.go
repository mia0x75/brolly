package dnssec

import (
	"strconv"
	"testing"

	"github.com/miekg/dns"
)

func BenchmarkAnswerTerminalCycle(b *testing.B) {
	for _, count := range []int{100, 500, 2500} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			records := aliasCycle(count)
			question := dns.Question{Name: "x0.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET}
			for b.Loop() {
				_, _, _ = answerTerminal(b.Context(), records, question)
			}
		})
	}
}
