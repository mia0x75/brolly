# Network configuration

In order, to benefit from all the advantages of brolly like ad-blocking, privacy and speed, it is necessary to use
brolly as DNS server for your devices. You can configure DNS server on each device manually or use DHCP in your network
router and push the right settings to your device. With this approach, you will configure brolly only once in your
router and each device in your network will automatically use brolly as DNS server.

## Transparent configuration with DHCP

Let us assume, brolly is installed on a Raspberry PI with fix IP address `192.168.178.2`. Each device which connects to
the router will obtain an IP address and receive the network configuration. The IP address of the Raspberry PI should be
pushed to the device as DNS server.

```
┌──────────────┐         ┌─────────────────┐
│              │         │ Raspberry PI    │
│  Router      │         │   brolly        │        
│              │         │ 192.168.178.2   │            
└─▲─────┬──────┘         └────▲────────────┘        
  │1    │                     │  3                  
  │     │                     │                         
  │     │                     │ 
  │     │                     │                     
  │     │                     │
  │     │                     │
  │     │                     │
  │     │       ┌─────────────┴──────┐
  │     │   2   │                    │
  │     └───────►  Network device    │
  │             │    Android         │
  └─────────────┤                    │
                └────────────────────┘
```

**1** - Network device asks the DHCP server (on Router) for the network configuration

**2** - Router assigns a free IP address to the device and says "Use 192.168.178.2" as DNS server

**3** - Clients makes DNS queries and is happy to use **brolly** :smile:

!!! warning

    It is necessary to assign the server which runs brolly (e.g. Raspberry PI) a fix IP address.

### Example configuration with FritzBox

To configure the DNS server in the FritzBox, please open in the FritzBox web interface:

* in navigation menu on the left side: Home Network -> Network
* Network Settings tab on the top
* "IPv4 Configuration" Button at the bottom op the page
* Enter the IP address of brolly under "Local DNS server", see screenshot

![FritzBox DNS configuration](fb_dns_config.png "Logo Title Text 1")

## HTTPS management and public DoH

The management service is a separate HTTPS listener, configured with
`ports.admin`. It serves the dashboard at `/`, login at `/login/`, and management
API/debug routes. `ports.http` serves only HTTP DoH; `ports.https` and optional
HTTP/3 serve only encrypted DoH. Public DoH never exposes management routes,
and the management listener never answers DoH.

Set credentials with `brolly auth --username admin` before exposing management
outside explicit loopback IPs. Configure `certFile` and `keyFile` with a trusted
certificate matching the management hostname/IP; these files are shared with
DoH and DoT. The generated self-signed certificate is not trusted by default and
may not match the access address. Client rejection of that certificate does not
mean the server has crashed.

Keep the dashboard, login and API on the same HTTPS origin. If reverse-proxying
management, use an HTTPS upstream and preserve the public `Host` header.
Cross-origin management requests are not supported. See
[Management authentication](configuration.md#management-authentication).

## Running brolly behind a reverse proxy

When Brolly's HTTP / DoH listener is fronted by a reverse proxy
(nginx, Traefik, Caddy, HAProxy, ...), the TCP peer Brolly sees is
the proxy, not the real client. To preserve per-client behavior
(client groups, query logging, custom DNS rules), Brolly inspects
forwarding headers in this fixed precedence order:

1. **`Forwarded`** (RFC 7239) — the standardized header. The first
   `for=` parameter wins. Both `for=192.0.2.43` and
   `for="[2001:db8::1]:8080"` are accepted.
2. **`X-Forwarded-For`** — the de facto standard. The leftmost IP in
   the comma-separated list wins (per convention, it is the original
   client).
3. **`RemoteAddr`** — direct TCP peer; used when no forwarding header
   is present.

The first header found wins; later headers are ignored. So if your
proxy sets both `Forwarded` and `X-Forwarded-For`, Brolly uses
`Forwarded`.

!!! warning

    Brolly uses `Forwarded` / `X-Forwarded-For` whenever those
    headers are present; this is not a separate feature you can
    enable or disable. If Brolly is reachable directly by clients,
    they can send these headers themselves and spoof their identity.
    Ensure Brolly is only reachable through a trusted reverse proxy,
    or that the proxy strips any incoming `Forwarded` /
    `X-Forwarded-For` headers and overwrites them with trusted values.

!!! example "nginx"

    ```nginx
    location /dns-query {
        proxy_pass http://brolly-backend:8080/dns-query;
        proxy_set_header X-Forwarded-For $remote_addr;
    }
    ```

!!! example "Traefik (dynamic file config)"

    ```yaml
    http:
      services:
        brolly:
          loadBalancer:
            servers:
              - url: "http://brolly-backend:8080"
      middlewares: {}
      # Traefik sets X-Forwarded-For automatically; no extra config needed.
    ```

## Running DoT/DoH behind a TCP proxy

For DNS-over-TLS and HTTPS passthrough, HTTP forwarding headers are not
available before Brolly handles the TLS connection. Enable the HAProxy PROXY
protocol on the Brolly listener and configure the proxy to send it.

!!! warning

    List a listener under `ports.proxyProtocol` only when it is reachable only
    from trusted proxies. When enabled, Brolly requires a PROXY protocol header
    and uses the source address from that header as the client IP.

    The PROXY protocol only covers TCP listeners. HTTP/3 (QUIC/UDP) cannot carry
    a PROXY protocol header, so enabling `https` here automatically disables
    HTTP/3. Plain DNS-over-UDP is likewise unaffected by `dns`.

    The `http` and `https` listeners serve DoH only. Enabling PROXY protocol
    makes direct connections to those DoH ports fail; clients must connect
    through the trusted proxy. The separate HTTPS management listener
    (`ports.admin`) does not use PROXY protocol and is unaffected.

!!! example "Brolly"

    ```yaml
    ports:
      https: 443
      tls: 853
      proxyProtocol:
        - https
        - tls
    ```

!!! example "nginx stream"

    ```nginx
    stream {
        upstream brolly_dot {
            server brolly-backend:853;
        }

        server {
            listen 853;
            proxy_pass brolly_dot;
            proxy_protocol on;
        }

        upstream brolly_doh {
            server brolly-backend:443;
        }

        server {
            listen 443;
            proxy_pass brolly_doh;
            proxy_protocol on;
        }
    }
    ```
