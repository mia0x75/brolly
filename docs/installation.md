# Installation

You can choose one of the following installation options:

* Run as standalone binary
* Run as docker container

## Prepare your configuration

Brolly supports single or multiple YAML files as configuration. Create new `config.yml` with your configuration
(see [Configuration](configuration.md) for more details and all configuration options).

Simple configuration file, which enables only basic features:

```yaml
upstreams:
  groups:
    default: # (1)!
      - 46.182.19.48
      - 80.241.218.68
      - tcp-tls:fdns1.dismail.de:853
      - https://dns.digitale-gesellschaft.ch/dns-query
blocking:
  denylists:
    ads: # (2)!
      - https://raw.githubusercontent.com/StevenBlack/hosts/master/hosts
  clientGroupsBlock:
    default:
      - ads
ports:
  dns: 53 # (3)!
  admin: 4000
queryLog:
  target: ./logs/ # (4)!
```

1.  Upstream DNS resolvers brolly forwards allowed queries to. Plain IPs as well as `tcp-tls:` (DoT) and `https://` (DoH) endpoints are supported.
2.  A named denylist group. Each entry is a URL or local file with hosts/domains to block; reference it from `clientGroupsBlock`.
3.  Listening ports — `dns` serves DNS (UDP/TCP), `admin` serves the HTTPS management API and dashboard. Optional `http`/`https` ports serve DoH only.
4.  Query history and dashboard statistics are stored in `brolly.db` inside this directory. Before running the standalone binary, create `logs` and make it writable by the runtime user. For containers, use `/logs/` with the persistent volume shown below.

### Set the administrator password

After downloading the binary, set credentials before starting this configuration:

```sh
./brolly auth --config config.yml --username admin
```

The command prompts twice without echoing the password and atomically writes an
Argon2id hash with file permissions `0600`. Use the same command to reset the
password. The server user must be able to read the resulting file; the CLI user
needs write access to its directory. Docker users can use the one-off command
below instead.

The dashboard is at `https://<brolly-host>:4000/`, with login at `/login/`.
Configure `certFile` and `keyFile` with a trusted certificate matching this
hostname/IP. The generated self-signed certificate is not trusted by default,
may not match the access address, and is rejected by the CLI. See
[Management authentication](configuration.md#management-authentication).

## Run Brolly

=== "Standalone binary"

    Download the binary for your architecture from [GitHub](https://github.com/mia0x75/brolly/releases).
    Run `mkdir -p logs`, then `./brolly --config config.yml`.

    !!! warning

        To bind a **privileged port (< 1024, e.g. 53 or 853)** as a non-root user on
        Linux, the binary needs the `NET_BIND_SERVICE` capability. Add it with
        `setcap 'cap_net_bind_service=+ep' ./brolly`, run as root (not recommended),
        or configure a port >= 1024.

        Release binaries use CGO and cannot promote a permitted-only capability to
        effective at startup. Under a restricted capability bounding set, allow
        `CAP_NET_BIND_SERVICE` in that set and ensure it is effective in the running
        process. `setcap 'cap_net_bind_service=+p'` alone is insufficient; file
        capabilities cannot restore a capability removed from the bounding set.
        If effective permission cannot be granted, configure a port >= 1024.

=== "Docker"

    Set `queryLog.target` to `/logs/` in the configuration above. The persistent volume below preserves query history when the container is recreated.

    Keep the configuration in a directory so the running container can see
    atomic credential replacements. Prepare credentials as the image's UID 100:

    ```sh
    mkdir -p config
    cp config.yml config/config.yml
    sudo chown 100:100 config config/config.yml
    docker run --rm -it -v "$PWD/config:/config" ghcr.io/mia0x75/brolly \
      auth --config /config --username admin
    ```

    Rerun the same one-off auth command to reset a running container's password.
    The server can keep the configuration directory mounted read-only; the
    one-off auth container needs the writable mount shown above. Do not mount a
    single config file for live resets: replacing it on the host can leave the
    running container reading the old inode until the container is recreated.

    !!! note "Running under a restricted runtime"

        The image uses `cap_net_bind_service=+p` (permitted only) on its binary.
        This lets the binary execute when the runtime drops all capabilities,
        but does not guarantee permission to bind privileged ports. The CGO build
        cannot automatically promote the capability to effective at startup.

        - **Ports >= 1024** require no capability.
        - **Ports still protected by the kernel (e.g. 53/853)** require
          `NET_BIND_SERVICE` in the bounding set and effective in the process after
          executing the binary. Check the runtime's capability settings: a file's
          `+p` bit alone is insufficient. If effective permission cannot be granted,
          configure a port >= 1024.

    !!! note "Writable mounts and file permissions"

        The container runs as the unprivileged user `brolly` (**UID 100**, primary **GID 0**).
        A named group `brolly` (**GID 100**) is also defined, so `user: "brolly:brolly"` works.
        Any directory Brolly
        writes to - the query log target, or `loading.downloads.cachePath` - must be
        writable by that user, otherwise Brolly logs a `permission denied` error and
        continues without writing.

        The image ships `/app/cache` and `/logs` pre-created and owned by UID 100, so
        mounting a **named volume** over either path works with no host-side setup:

        ```sh
        docker run -v brolly_cache:/app/cache ... ghcr.io/mia0x75/brolly
        ```

        A **bind mount** always keeps the host directory's ownership, so it needs one of:

        - `chown -R 100:100 /path/on/host` before starting the container, or
        - run as the host user that owns the directory:
          `docker run -u "$(id -u):$(id -g)" ...`, or in compose
          `user: "1000:1000"`.

        Configuration and TLS private-key files must also be readable by UID 100.
        The auth command writes credentials with mode `0600`, so preserve the
        container user's ownership rather than making them world-readable.

    Brolly Docker images are published as `ghcr.io/mia0x75/brolly` on GitHub Container Registry.

    Without an explicit tag, Docker uses `latest`, which follows the highest stable version that has passed the release checks and been published.
    Select a version tag to use a preview release. An older release finishing later cannot move `latest` backward.

    === "docker run"

        Execute the following command from the command line:

        ```sh
        docker run --name brolly -v /path/to/config:/config:ro -v brolly_logs:/logs \
          -e BROLLY_CONFIG_FILE=/config -p 127.0.0.1:4000:4000 \
          -p 53:53/tcp -p 53:53/udp ghcr.io/mia0x75/brolly
        ```

    === "Docker Compose"

        Create the following `docker-compose.yml` file:

        ```yaml
        services:
          brolly:
            image: ghcr.io/mia0x75/brolly
            container_name: brolly
            restart: unless-stopped
            # Optional the instance hostname for logging purpose
            hostname: brolly-hostname
            ports:
              - "53:53/tcp"
              - "53:53/udp"
              - "127.0.0.1:4000:4000/tcp" # HTTPS management; change the host bind for trusted LAN access
            environment:
              - BROLLY_CONFIG_FILE=/config
              - TZ=Europe/Berlin # Optional to synchronize the log timestamp with host
            volumes:
              # Optional to synchronize the log timestamp with host
              - /etc/localtime:/etc/localtime:ro
              # config directory, prepared with the auth command above
              - ./config:/config:ro
              - brolly_logs:/logs
        volumes:
          brolly_logs:
        ```

        Then start the container with:

        ```sh
        docker compose up -d
        ```

## Container configuration file

You can define the location of the config file in the container with environment variable `BROLLY_CONFIG_FILE`.
Using this environment variable a folder containing configuration files can also be specified.
Default value is `/app/config.yml`.

!!! note "Legacy: `CONFIG_FILE`"

    `CONFIG_FILE` is accepted as a fallback when `BROLLY_CONFIG_FILE` is
    unset. New deployments should use `BROLLY_CONFIG_FILE`.

## Advanced docker-compose setup

The following example stores SQLite query history in a local Docker volume and mounts local
allowlist and denylist directories. Set `queryLog.target` to `/logs/brolly.db` in the configuration;
list paths can use `/app/allowlists/allowlist.txt`.

!!! warning

    Keep the active database on a local filesystem, not on SAMBA/CIFS, NFS or other network shares.
    SQLite WAL requires shared memory and reliable file locking on the same host.
    Use network shares only for completed backups made through SQLite's backup facilities or while
    Brolly is stopped. See [SQLite query log](configuration.md#sqlite-query-log).

!!! example

    ```yaml
    services:
      brolly:
        image: ghcr.io/mia0x75/brolly
        container_name: brolly
        restart: unless-stopped
        ports:
          - "53:53/tcp"
          - "53:53/udp"
          - "127.0.0.1:4000:4000/tcp" # HTTPS management API and dashboard
        environment:
          - BROLLY_CONFIG_FILE=/config
          - TZ=Europe/Berlin
        volumes:
          # config directory, including administrator credentials
          - ./config:/config:ro
          # Keep the active SQLite database on local storage.
          - queryLogs:/logs
          # put your custom allow/denylists in these directories
          - ./denylists:/app/denylists/
          - ./allowlists:/app/allowlists/

    volumes:
      queryLogs:
        driver: local
    ```

    !!! note

        The `./denylists` and `./allowlists` bind mounts above are only read by Brolly,
        so they need no ownership changes. See the permission note under
        [Run Brolly](#run-brolly) if you add a writable bind mount.

## Multiple configuration files

For complex setups, pass a folder containing YAML files. Brolly recursively
merges them in lexical path order; later scalar and list values override earlier
ones. See [Multiple configuration files](configuration.md#multiple-configuration-files).

```sh
./brolly --config ./config/
```

!!! warning

    Duplicate keys within a single YAML document are rejected. In directory mode,
    `brolly auth --config ./config/ --username admin` updates the last YAML file.
