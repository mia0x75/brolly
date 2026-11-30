[![GitHub Workflow Status](https://img.shields.io/github/actions/workflow/status/mia0x75/brolly/makefile.yml "Make")](https://github.com/mia0x75/brolly/actions/workflows/makefile.yml)
[![GitHub Workflow Status](https://img.shields.io/github/actions/workflow/status/mia0x75/brolly/release.yml "Release")](https://github.com/mia0x75/brolly/actions/workflows/release.yml)
[![GitHub latest version](https://img.shields.io/github/v/release/mia0x75/brolly "Latest version")](https://github.com/mia0x75/brolly/releases)
[![GitHub Release Date](https://img.shields.io/github/release-date/mia0x75/brolly "Latest release date")](https://github.com/mia0x75/brolly/releases)
[![GitHub go.mod Go version](https://img.shields.io/github/go-mod/go-version/mia0x75/brolly "Go version")](#)

# Brolly

Brolly is a DNS proxy and ad-blocker for the local network written in Go.

## Screenshots

The dashboard is served by the Brolly binary itself at `/` on the HTTPS
management listener (`ports.admin`) - no separate web server or external database.

### Overview

![Dashboard overview with the all-time counters, the blocking status and the queries-over-time chart](https://raw.githubusercontent.com/mia0x75/brolly/main/screenshots/overview.png)

Query totals, blocking controls, cache statistics and traffic charts for 1h,
24h, 7d and 30d, with per-client filtering.

Average response time excludes dropped queries, errors and DNSSEC failures;
query logs retain individual response durations.

### Top lists

![Top lists with the most active domains and clients](https://raw.githubusercontent.com/mia0x75/brolly/main/screenshots/top-lists.png)

Most active domains and clients, ranked separately for all and blocked
queries. Choose a time window and show 5, 10, 25 or 50 rows.

### Query logs

![Query logs table with filters and pagination](https://raw.githubusercontent.com/mia0x75/brolly/main/screenshots/query-logs.png)

Search queries by domain, client, response type or record type, inspect
response reasons and durations, and enable automatic refresh.

## Features

- **Blocking:** Client-group allow/denylists, automatic list reloads and regex
  rules, with checks for domains, CNAME chains and response IP addresses.
- **DNS routing:** Custom DNS records, conditional forwarding and upstream
  resolvers per client group.
- **Caching:** Configurable DNS answer caching and concurrent upstream
  resolvers to reduce external queries.
- **Protocols:** UDP, TCP, DNS over HTTPS, TLS and QUIC, including HTTP/3.
- **Security and privacy:** DNSSEC validation, EDNS support, configurable
  blocklists and upstream resolvers, and no telemetry.
- **Management security:** Single-administrator login with Argon2id passwords
  on an HTTPS listener separate from public DoH.
- **Dashboard and API:** Embedded dashboard, SQLite query logs with configurable
  retention, REST endpoints and a CLI. No external database is required.
- **Configuration:** One or more YAML files.
- **Deployment:** A single binary with the dashboard embedded and multi-arch Docker
  images for x86-64, ARMv7 and ARM64.

## Documentation

- [Installation](docs/installation.md)
- [Configuration](docs/configuration.md) and [example YAML](docs/config.yml)
- [CLI and API](docs/interfaces.md)

## Acknowledgements

Brolly is based on [Blocky](https://github.com/0xERR0R/blocky) by
[0xERR0R](https://github.com/0xERR0R); its dashboard grew out of
[blocky-ui](https://github.com/GabeDuarteM/blocky-ui) by
[GabeDuarteM](https://github.com/GabeDuarteM). Thanks to their contributors.
