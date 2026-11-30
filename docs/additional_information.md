# Additional information

## Print current configuration

On Unix-like systems, send `SIGUSR1` to the running process to log the current
resolver configuration, listeners, and runtime statistics. This signal handler
is not available on Windows.

!!! hint

    Use `kill -s USR1 <PID>` or `docker kill -s SIGUSR1 brolly` for a container.

## Debug / Profiling

[pprof](https://golang.org/pkg/net/http/pprof/) is disabled by default. Enable
`debug.pprof: true` to serve `/debug/pprof/` on the HTTPS management listener
(`ports.admin`). It is never served on public HTTP, HTTPS or HTTP/3 DoH.
When authentication is enabled, profiling requests accept a CLI Bearer token
or a browser session Cookie. Cookie-authenticated writes also require
`X-Brolly-CSRF: 1`; the CLI Bearer example remains unchanged.

```sh
curl https://<brolly-host>:<admin-port>/debug/pprof/ \
  -H "Authorization: Bearer $BROLLY_API_TOKEN"
```

## List sources

Some links/ideas for lists:

### Denylists

* [https://github.com/StevenBlack/hosts](https://github.com/StevenBlack/hosts)
* [https://github.com/nickspaargaren/no-google](https://github.com/nickspaargaren/no-google)
* [https://github.com/hagezi/dns-blocklists](https://github.com/hagezi/dns-blocklists)
* [https://github.com/Perflyst/PiHoleBlocklist](https://github.com/Perflyst/PiHoleBlocklist)
* [https://github.com/kboghdady/youTube_ads_4_pi-hole](https://github.com/kboghdady/youTube_ads_4_pi-hole)
* [https://github.com/chadmayfield/my-pihole-blocklists](https://github.com/chadmayfield/my-pihole-blocklists)

!!! warning

    Use only denylists from the sources you trust!

### Allowlists

* [https://github.com/anudeepND/whitelist](https://github.com/anudeepND/whitelist)

## List of public DNS servers

!!! warning

    DNS server provider has access to all your DNS queries (all visited domain names). Some DNS providers can use (tracking, analyzing, profiling etc.). It is recommended to use different DNS upstream servers in brolly to distribute your DNS queries over multiple providers.

    Please read the description before using the DNS server as upstream. Some of them provide already an ad-blocker, some
    filters other content. If you use external DNS server with included ad-blocker, you can't choose which domains should be
    blocked, and you can't use allowlisting.

This is only a small excerpt of all free available DNS servers and should only be understood as an idee.

!!! info

    I will **NOT** rate the DNS providers in the list. This list is sorted alphabetically.

* [AdGuard](https://adguard.com/en/adguard-dns/setup.html)
* [Cloudflare](https://one.one.one.one/)
* [Comodo](https://www.comodo.com/secure-dns/)
* [DigitalCourage](https://digitalcourage.de/support/zensurfreier-dns-server)
* [DigitaleGesellschaft](https://www.digitale-gesellschaft.ch/dns/)
* [Dismail](https://dismail.de/info.html#dns)
* [dnsforge](https://dnsforge.de/)
* [Google](https://developers.google.com/speed/public-dns)
* [OpenDNS](https://www.opendns.com/setupguide/#familyshield)
* [Quad9](https://www.quad9.net/)
* [UncensoredDNS](https://blog.uncensoreddns.org/dns-servers/)

## Project links

### Code repository

[:material-github:GitHub](https://github.com/mia0x75/brolly)

### Container Registry

Image reference: `ghcr.io/mia0x75/brolly`.

## Developer Information

### Docker Images

The development image workflow runs on pushes to `main` and tags matching `v*`.
In the project repository, `main` publishes the `main` and `development` image
tags. Tag pushes publish separate verification previews named
`refs-tags-v<VERSION>-<HASH>`; copy the exact image reference from the workflow
output. These previews do not update release or `latest` image tags.

On forks, `main` image builds are disabled. Set the `DEVELOPMENT_DOCKER` secret
to `true` to enable tag preview builds. Registry authentication uses `CR_PAT`
when set, otherwise `GITHUB_TOKEN`; the repository needs package write access.

Container images carry `org.opencontainers.image.source` to identify the source repository.
For an existing package, complete these steps before rerunning the workflow:

1. On the package page, use **Connect repository** to select the repository running the workflow.
2. In **Package settings → Manage Actions access**, grant that repository **Write** access if it is not already inherited.
3. In **Package settings → Danger Zone → Change visibility**, select **Public** to allow unauthenticated pulls.

GHCR packages start as **Private**, even for public repositories. Visibility is not inherited from the repository,
and changing a package to **Public** cannot be reversed.
