package resolver

import (
	"github.com/mia0x75/brolly/helpertest/dnstest"
	"github.com/miekg/dns"
)

func panicOnError(message string, err error) {
	dnstest.PanicOnError(message, err)
}

func rrAnswerFn(answers ...string) func(request *dns.Msg) *dns.Msg {
	return dnstest.RRAnswerFn(answers...)
}

func errorAnswerFn(errorCode int) func(request *dns.Msg) *dns.Msg {
	return dnstest.ErrorAnswerFn(errorCode)
}

func mockReply(request, response *dns.Msg) *dns.Msg {
	return dnstest.MockReply(request, response)
}
