package dnssec

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/miekg/dns"
)

type countedAnswerRecord struct {
	dns.RR

	visits *int
}

func (r countedAnswerRecord) Header() *dns.RR_Header {
	*r.visits++

	return r.RR.Header()
}

func aliasCycle(count int) []dns.RR {
	records := make([]dns.RR, count)
	for i := range records {
		records[i] = &dns.CNAME{
			Hdr:    dns.RR_Header{Name: fmt.Sprintf("x%d.example.", i), Rrtype: dns.TypeCNAME, Class: dns.ClassINET},
			Target: fmt.Sprintf("x%d.example.", (i+1)%count),
		}
	}

	return records
}

func TestAnswerTerminalBoundsRecordVisits(t *testing.T) {
	t.Parallel()
	const aliases = 100
	visits := 0
	records := append(aliasCycle(aliases), countedAnswerRecord{
		RR:     &dns.TXT{Hdr: dns.RR_Header{Name: "unrelated.example.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}},
		visits: &visits,
	})
	_, _, err := answerTerminal(t.Context(), records, dns.Question{Name: "x0.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
	if err == nil || visits > 2 {
		t.Fatalf("cyclic answer error=%v; unrelated record inspected %d times, want at most twice", err, visits)
	}
}

func TestAnswerValidationHonorsCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	visits := 0
	record := countedAnswerRecord{
		RR:     &dns.TXT{Hdr: dns.RR_Header{Name: "unrelated.example.", Rrtype: dns.TypeTXT, Class: dns.ClassINET}},
		visits: &visits,
	}
	validator := &Validator{logger: slog.New(slog.DiscardHandler)}
	verdict := validator.Validate(ctx, &dns.Msg{Answer: append(aliasCycle(2), record)},
		dns.Question{Name: "x0.example.", Qtype: dns.TypeA, Qclass: dns.ClassINET})
	if visits != 0 || verdict.Result != ValidationResultBogus {
		t.Fatalf("cancelled validation inspected %d records and returned %s", visits, verdict.Result)
	}
}

func TestAnswerTerminal(t *testing.T) {
	t.Parallel()
	alias := func(name, target string) dns.RR {
		return &dns.CNAME{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET}, Target: target}
	}
	address := &dns.A{Hdr: dns.RR_Header{Name: "end.example.", Rrtype: dns.TypeA, Class: dns.ClassINET}}
	tests := []struct {
		name     string
		records  []dns.RR
		qtype    uint16
		terminal string
		complete bool
		valid    bool
	}{
		{"unordered chain", []dns.RR{address, alias("middle.example.", "end.example."), alias("ALIAS.EXAMPLE.", "Middle.Example.")}, dns.TypeA, "end.example.", true, true},
		{"alias only", []dns.RR{alias("alias.example.", "end.example.")}, dns.TypeA, "end.example.", false, true},
		{"direct CNAME query", []dns.RR{alias("alias.example.", "end.example.")}, dns.TypeCNAME, "alias.example.", true, true},
		{"cycle", []dns.RR{alias("alias.example.", "middle.example."), alias("middle.example.", "alias.example.")}, dns.TypeA, "alias.example.", false, false},
		{"conflicting aliases", []dns.RR{alias("alias.example.", "one.example."), alias("alias.example.", "two.example.")}, dns.TypeA, "alias.example.", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			name, complete, err := answerTerminal(t.Context(), tt.records, dns.Question{Name: "alias.example.", Qtype: tt.qtype, Qclass: dns.ClassINET})
			valid := err == nil
			if name != tt.terminal || complete != tt.complete || valid != tt.valid {
				t.Fatalf("got (%s, %t, %t), want (%s, %t, %t)", name, complete, valid, tt.terminal, tt.complete, tt.valid)
			}
		})
	}
}

func TestWorstValidationResult(t *testing.T) {
	t.Parallel()
	order := []ValidationResult{ValidationResultSecure, ValidationResultInsecure, ValidationResultIndeterminate, ValidationResultBogus}
	for i, a := range order {
		for j, b := range order {
			t.Run(a.String()+"/"+b.String(), func(t *testing.T) {
				t.Parallel()
				want := order[max(i, j)]
				if got := worst(a, b); got != want {
					t.Fatalf("got %s, want %s", got, want)
				}
			})
		}
	}
}

func TestNSEC3HashVector(t *testing.T) {
	t.Parallel()
	validator := &Validator{}
	for range 100 {
		got, err := validator.computeNSEC3Hash("EXAMPLE", dns.SHA1, "AABBCCDD", 12)
		if err != nil || got != "0P9MHAVEQVM6T7VBL5LOP2U3T2RP3TOM" {
			t.Fatalf("RFC 5155 vector: got %q, %v", got, err)
		}
	}
}
