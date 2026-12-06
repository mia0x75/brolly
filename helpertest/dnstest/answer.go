package dnstest

import (
	"fmt"
	"strings"

	"github.com/miekg/dns"
)

// Helpers shared by the mock upstream servers (UDP/TCP, DoT, DoQ) to build
// answer functions and finalize replies, so the identical logic isn't copied
// per protocol.

// PanicOnError panics with message and err when err is not nil. The mock servers
// use it instead of util.FatalOnError: FatalOnError calls os.Exit, which skips
// Go's coverage-profile flush and leaves ginkgo's recursive coverage merge with
// a missing <package>/coverage.txt. Panicking turns the failure into a normal
// spec failure while still letting the binary flush its coverage.
func PanicOnError(message string, err error) {
	if err != nil {
		panic(fmt.Errorf("%s: %w", strings.TrimRight(strings.TrimSpace(message), ":"), err))
	}
}

// RRAnswerFn returns a mock answer function that replies with the given resource
// records (in dns.NewRR text form).
func RRAnswerFn(answers ...string) func(request *dns.Msg) *dns.Msg {
	return func(_ *dns.Msg) *dns.Msg {
		msg := new(dns.Msg)

		for _, a := range answers {
			rr, err := dns.NewRR(a)
			PanicOnError("can't create RR", err)

			msg.Answer = append(msg.Answer, rr)
		}

		return msg
	}
}

// ErrorAnswerFn returns a mock answer function that replies with the given Rcode.
func ErrorAnswerFn(errorCode int) func(request *dns.Msg) *dns.Msg {
	return func(_ *dns.Msg) *dns.Msg {
		msg := new(dns.Msg)
		msg.Rcode = errorCode

		return msg
	}
}

// MockReply turns the response produced by a mock answer function into a reply to
// request. dns.Msg.SetReply resets Rcode to success, so a non-success Rcode set
// by the answer function is restored afterwards.
func MockReply(request, response *dns.Msg) *dns.Msg {
	rCode := response.Rcode
	response.SetReply(request)

	if rCode != 0 {
		response.Rcode = rCode
	}

	return response
}
