package resolver

import (
	"testing"

	"github.com/miekg/dns"
)

func TestPaddedQueryDoesNotMutateRequest(t *testing.T) {
	request := new(dns.Msg)
	request.SetQuestion("example.com.", dns.TypeA)

	query := paddedQuery(request, true)

	if request.IsEdns0() != nil {
		t.Fatal("original request was mutated")
	}
	if query.IsEdns0() == nil {
		t.Fatal("padded query has no OPT record")
	}
	if query.Len()%queryPaddingBlockSize != 0 {
		t.Fatalf("query length = %d, want a multiple of %d", query.Len(), queryPaddingBlockSize)
	}
}
