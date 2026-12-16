package storage

type typeCode struct {
	code int
	name string
}

// These assignments are storage contracts, independent of dependency enum ordering.
func queryTypes() []typeCode {
	return []typeCode{
		{1, "A"},
		{2, "NS"},
		{5, "CNAME"},
		{6, "SOA"},
		{12, "PTR"},
		{15, "MX"},
		{16, "TXT"},
		{28, "AAAA"},
		{33, "SRV"},
		{35, "NAPTR"},
		{43, "DS"},
		{46, "RRSIG"},
		{47, "NSEC"},
		{48, "DNSKEY"},
		{50, "NSEC3"},
		{51, "NSEC3PARAM"},
		{52, "TLSA"},
		{64, "SVCB"},
		{65, "HTTPS"},
		{252, "AXFR"},
		{255, "ANY"},
		{256, "URI"},
		{257, "CAA"},
	}
}

func responseTypes() []typeCode {
	return []typeCode{
		{1, "RESOLVED"},
		{2, "CACHED"},
		{3, "BLOCKED"},
		{4, "CONDITIONAL"},
		{5, "CUSTOMDNS"},
		{6, "HOSTSFILE"},
		{7, "FILTERED"},
		{8, "NOTFQDN"},
		{9, "SPECIAL"},
		{10, "SYNTHESIZED"},
		{11, "REBIND"},
		{12, "BOGUS"},
	}
}

func queryTypeCode(value string) int                 { return encodeType(value, queryTypes()) }
func responseTypeCode(value string) int              { return encodeType(value, responseTypes()) }
func queryTypeName(code int, fallback string) string { return decodeType(code, fallback, queryTypes()) }

func responseTypeName(code int, fallback string) string {
	return decodeType(code, fallback, responseTypes())
}

func encodeType(value string, codes []typeCode) int {
	for _, entry := range codes {
		if entry.name == value {
			return entry.code
		}
	}

	return 0
}

func decodeType(code int, fallback string, codes []typeCode) string {
	for _, entry := range codes {
		if entry.code == code {
			return entry.name
		}
	}

	return fallback
}

func typeFallback(code int, value string) string {
	if code != 0 {
		return ""
	}

	return value
}
