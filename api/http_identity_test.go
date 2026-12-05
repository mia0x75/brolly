package api

import (
	"context"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestQueryTrustedProxyIdentity(t *testing.T) {
	_, trusted, err := net.ParseCIDR("192.0.2.10/32")
	require.NoError(t, err)
	querier := NewMockQuerier(t)
	querier.EXPECT().Query(mock.Anything, "example.com", net.ParseIP("198.51.100.1"), "host.example.", dns.Type(dns.TypeA)).Return(&model.Response{Res: new(dns.Msg)}, nil).Once()
	impl := NewOpenAPIInterfaceImpl(nil, querier, nil, nil, nil, trusted)
	req := httptest.NewRequestWithContext(t.Context(), "POST", "http://example.com/api/query", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.1")
	_, err = impl.Query(context.WithValue(t.Context(), httpReqCtxKey{}, req), QueryRequestObject{Body: &QueryJSONRequestBody{Query: "host.example", Type: "A"}})
	require.NoError(t, err)
}
