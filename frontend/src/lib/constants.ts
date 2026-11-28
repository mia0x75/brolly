export const DENYZER_DNS_RECORD_TYPES = [
  "A",
  "AAAA",
  "CNAME",
  "MX",
  "TXT",
] as const;
export type DnsRecordType = (typeof DENYZER_DNS_RECORD_TYPES)[number];

export function isDnsRecordType(value: string): value is DnsRecordType {
  return DENYZER_DNS_RECORD_TYPES.includes(value as DnsRecordType);
}

/**
 * Denyzer DNS response types indicating how a query was handled.
 * Sorted by most common first.
 *
 * - RESOLVED: Query was resolved by an external upstream DNS server
 * - BLOCKED: Query was blocked by a blocklist
 * - CACHED: Response was served from Denyzer's internal cache
 * - CONDITIONAL: Resolved by conditional upstream (e.g., different DNS for internal domains)
 * - CUSTOMDNS: Resolved by a custom DNS rule defined in Denyzer's config
 * - HOSTSFILE: Resolved from a hosts file (e.g., /etc/hosts)
 * - SPECIAL: Resolved by special-use domain resolver (e.g., .local, .localhost)
 * - FILTERED: Query was filtered by query type (e.g., blocking all AAAA records)
 * - NOTFQDN: Query was rejected because it wasn't a fully qualified domain name
 */
export const DENYZER_RESPONSE_TYPES = [
  "RESOLVED",
  "BLOCKED",
  "CACHED",
  "CONDITIONAL",
  "CUSTOMDNS",
  "HOSTSFILE",
  "SPECIAL",
  "FILTERED",
  "NOTFQDN",
  "BOGUS",
  "REBIND",
  "SYNTHESIZED",
] as const;
export type ResponseType = (typeof DENYZER_RESPONSE_TYPES)[number];

export function isResponseType(value: string): value is ResponseType {
  return DENYZER_RESPONSE_TYPES.includes(value as ResponseType);
}

export const TIME_RANGES = ["1h", "24h", "7d", "30d"] as const;
export type TimeRange = (typeof TIME_RANGES)[number];
