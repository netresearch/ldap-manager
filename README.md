# LDAP Manager

[![Template Drift](https://github.com/lufox-digital/ldap-manager/actions/workflows/check-template-drift.yml/badge.svg)](https://github.com/lufox-digital/ldap-manager/actions/workflows/check-template-drift.yml)
[![managed by netresearch/.github templates](https://img.shields.io/badge/template-netresearch%2F.github-2F99A4?logo=github)](https://github.com/lufox-digital/.github/tree/main/templates/go-app)

<div align="center">

<img src="./internal/web/static/logo.webp" height="256" alt="LDAP Manager Logo">

**Web-based LDAP administration interface for managing users, groups, and computers.**

Supports both Active Directory and OpenLDAP with per-user credential binding.

[![CI](https://github.com/lufox-digital/ldap-manager/actions/workflows/ci.yml/badge.svg)](https://github.com/lufox-digital/ldap-manager/actions/workflows/ci.yml)
[![Container](https://github.com/lufox-digital/ldap-manager/actions/workflows/container.yml/badge.svg)](https://github.com/lufox-digital/ldap-manager/actions/workflows/container.yml)
[![codecov](https://codecov.io/gh/netresearch/ldap-manager/graph/badge.svg)](https://codecov.io/gh/netresearch/ldap-manager)
[![License: MIT](https://img.shields.io/github/license/lufox-digital/ldap-manager)](LICENSE)
[![Go Version](https://img.shields.io/github/go-mod/go-version/lufox-digital/ldap-manager)](go.mod)
[![Release](https://img.shields.io/github/v/release/lufox-digital/ldap-manager)](https://github.com/lufox-digital/ldap-manager/releases/latest)
[![GHCR](https://img.shields.io/badge/ghcr.io-ldap--manager-blue?logo=docker)](https://github.com/lufox-digital/ldap-manager/pkgs/container/ldap-manager)

</div>

## Features

- Browse, search, and filter users, groups, and computers
- View and edit user details, group memberships, and attributes
- Per-user LDAP credential binding (no shared admin account required)
- Active Directory and OpenLDAP support with automatic detection
- Direct-bind authentication fallback for non-person accounts
- Configurable via environment variables or command-line flags
- LDAP connection pooling with health checks
- LRU caching with background refresh
- Distroless Docker image (13 MB, nonroot, read-only filesystem)
- Multi-platform builds (linux/amd64, linux/arm64, darwin, windows)

## Quick Start (local test run)

This section gets the app running on your own machine. It is not a production
setup — see [Production setup](#production-setup) before serving it to anyone else.

### Docker (Recommended)

```bash
docker run -d --name ldap-manager \
  -e LDAP_SERVER=ldaps://dc1.example.com:636 \
  -e LDAP_BASE_DN="DC=example,DC=com" \
  -e LDAP_READONLY_USER=readonly \
  -e LDAP_READONLY_PASSWORD=password \
  -e LDAP_IS_AD=true \
  -p 3000:3000 \
  ghcr.io/netresearch/ldap-manager:latest
```

Open <http://localhost:3000> and log in with your LDAP credentials.

Plain HTTP works on `localhost` only. Cookies are marked `Secure` by default, and
a browser keeps such a cookie over plain HTTP only for loopback addresses. Reach
the same container by IP or hostname over `http://` and every login fails with
`csrf: token invalid`, because the browser discarded the CSRF cookie. Put TLS in
front, or set `COOKIE_SECURE=false`.

### Docker Compose (Development)

The project includes a directory to develop against — OpenLDAP with seed data and ACLs, phpLDAPadmin, and an nginx TLS
reverse proxy:

```bash
docker compose --profile dev up -d   # OpenLDAP, phpLDAPadmin, nginx
make dev                             # the app itself, with templ watching
```

This gives you:

- **OpenLDAP** with pre-configured users (`admin/admin`, `jdoe/password`, `jsmith/password`)
- **phpLDAPadmin** on <http://localhost:8080>
- **nginx** TLS reverse proxy on <https://localhost:8443>, forwarding to the app you run with `make dev`

The app runs on the host rather than in a container, which is what makes the reload fast. HTTPS through nginx is also
the way to exercise the default `COOKIE_SECURE=true` locally — see [Production setup](#production-setup).

### Native Build

Prerequisites: Go 1.27+, [templ CLI](https://github.com/a-h/templ).

```bash
templ generate
go build -o ldap-manager ./cmd/ldap-manager

./ldap-manager \
  --ldap-server ldaps://dc1.example.com:636 \
  --active-directory \
  --base-dn DC=example,DC=com \
  --readonly-user readonly \
  --readonly-password readonly
```

The server listens on port 3000 by default. Set the `PORT` environment variable to override.

### Stack

Go + Fiber + Templ on the backend; [Pico CSS](https://picocss.com/) +
a hand-written `internal/web/static/app.css` + vendored htmx on the
frontend. No Node.js toolchain — vendored files are refreshed with
`bash scripts/vendor.sh`, which verifies SHA-256 checksums against
`scripts/vendor.lock`.

## Production setup

The app speaks plain HTTP and has no TLS of its own. Terminate TLS in front of it
(Traefik, nginx, Caddy) and keep `COOKIE_SECURE=true`, which is the default.

Three settings have to agree, or logins fail with a CSRF error:

- **The browser must reach the site over HTTPS.** Otherwise it discards the
  `Secure` session and CSRF cookies, and the login POST arrives without them.
- **The proxy must be trusted.** `TRUSTED_PROXIES` defaults to `127.0.0.0/8`,
  `::1/128` and `172.16.0.0/12`, which covers a sidecar terminator. A terminator
  on another network — a Kubernetes pod range, an external load balancer — has to
  be named, or the app keeps believing it serves plain HTTP and the CSRF
  middleware rejects the browser's `https://` origin with
  `csrf: origin does not match host`.

  Keep the list as narrow as the deployment allows. It also decides whose
  `X-Forwarded-For` the login rate limiter counts against, so a trusted peer can
  name its own client IP; a list wide enough to include ordinary clients lets
  them rotate that header and evade the brute-force limit.
- **`COOKIE_SECURE=false` belongs to plain-HTTP deployments only.** It stops the
  cookie problem and nothing else: credentials still cross the network in the
  clear. Use it for a local trial, not for a service others log into.

## Configuration

All options can be set via environment variables, a `.env` file, or command-line flags. Run `./ldap-manager --help` for
the full list.

| Environment Variable     | Flag                  | Default                             | Description                                                |
| ------------------------ | --------------------- | ----------------------------------- | ---------------------------------------------------------- |
| `LDAP_SERVER`            | `--ldap-server`       | (required)                          | LDAP URI (`ldap://` or `ldaps://`)                         |
| `LDAP_BASE_DN`           | `--base-dn`           | (required)                          | Base DN for LDAP searches                                  |
| `LDAP_IS_AD`             | `--active-directory`  | `false`                             | Enable Active Directory mode                               |
| `LDAP_READONLY_USER`     | `--readonly-user`     |                                     | Service account DN for background cache                    |
| `LDAP_READONLY_PASSWORD` | `--readonly-password` |                                     | Service account password                                   |
| `LDAP_ADMIN_GROUP`       | `--admin-group`       |                                     | Group DN whose members may view the password-expiry roster |
| `LDAP_TLS_SKIP_VERIFY`   | `--tls-skip-verify`   | `false`                             | Skip TLS certificate verification                          |
| `LDAP_TLS_MIN_VERSION`   | `--tls-min-version`   | `1.2`                               | Minimum TLS version for LDAPS (`1.0` to `1.3`)             |
| `LDAP_TLS_MAX_VERSION`   | `--tls-max-version`   | highest supported                   | Maximum TLS version for LDAPS (`1.0` to `1.3`)             |
| `LDAP_TLS_CIPHER_SUITES` | `--tls-cipher-suites` | Go defaults                         | TLS 1.0 to 1.2 cipher suites, comma-separated IANA names   |
| `LDAP_TLS_CA_FILE`       | `--tls-ca-file`       |                                     | PEM CA file, trusted in addition to the system store       |
| `LDAP_TLS_SERVER_NAME`   | `--tls-server-name`   | host of `LDAP_SERVER`               | Host name for SNI and certificate verification             |
| `PORT`                   |                       | `3000`                              | HTTP listen port                                           |
| `COOKIE_SECURE`          | `--cookie-secure`     | `true`                              | Require HTTPS for cookies                                  |
| `TRUSTED_PROXIES`        | `--trusted-proxies`   | `127.0.0.0/8,::1/128,172.16.0.0/12` | Peers whose `X-Forwarded-*` headers are believed           |
| `PERSIST_SESSIONS`       | `--persist-sessions`  | `false`                             | Persist sessions to BoltDB                                 |
| `SESSION_DURATION`       | `--session-duration`  | `30m`                               | Session lifetime                                           |
| `LOG_LEVEL`              | `--log-level`         | `info`                              | Log level (trace, debug, info, warn, error)                |

The `LDAP_TLS_*` options apply to `ldaps://` connections; see
[SSL/TLS for LDAPS](docs/user-guide/configuration.md#ssltls-for-ldaps).

When no readonly user is configured, the app uses per-user LDAP credentials for all operations and the background cache
is disabled.

### Password-expiry roster

`/password-expiry` lists accounts whose LDAP password is expiring, resolved live via
[simple-ldap-go](https://github.com/lufox-digital/simple-ldap-go)'s expiry API. It is **admin-only** and needs the service
account.

An admin is a member of `LDAP_ADMIN_GROUP` **or** an account carrying Active Directory's `adminCount=1`. Note that
`adminCount` is *sticky*: Active Directory sets it when an account joins a protected group and never clears it on
removal, so an account that was ever privileged keeps roster access. Prefer `LDAP_ADMIN_GROUP` membership where you want
access to track current privilege. On OpenLDAP there is no `adminCount`, so `LDAP_ADMIN_GROUP` is the only way to grant
access — without it, the roster is reachable by no one. Group membership is read from the user's `memberOf`, which
Active Directory populates automatically; an OpenLDAP deployment must have the `memberof` overlay enabled for the group
gate to work.

The default view shows accounts due within a window (`?days=`, default 30, capped at 366); a **Show all accounts**
toggle adds the never-expires and unknown accounts with a status badge. On OpenLDAP, expiry needs the `ppolicy` overlay;
accounts the directory reports nothing about show as `unknown`.

### Traefik Integration

For production deployments behind Traefik:

```bash
docker network create traefik

# In .env:
TRAEFIK_ENABLE=true
TRAEFIK_HOST=example.com
# Access: https://ldap-manager.example.com
```

## Screenshots

| Users List                                                                    | User Detail                                                                          |
| ----------------------------------------------------------------------------- | ------------------------------------------------------------------------------------ |
| <img src="./docs/assets/ldap_manager_users.png" width="400" alt="Users List"> | <img src="./docs/assets/ldap_manager_user_detail.png" width="400" alt="User Detail"> |

| Groups List                                                                     | Group Detail                                                                           |
| ------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------- |
| <img src="./docs/assets/ldap_manager_groups.png" width="400" alt="Groups List"> | <img src="./docs/assets/ldap_manager_group_detail.png" width="400" alt="Group Detail"> |

## Docker Image

Published to [GitHub Container Registry](https://github.com/lufox-digital/ldap-manager/pkgs/container/ldap-manager):

- **13 MB** distroless runtime (nonroot UID 65532, read-only filesystem, no shell)
- Multi-platform: `linux/amd64`, `linux/arm64`, `linux/arm/v7`
- OCI-compliant labels and health check built in

```bash
docker run -d --name ldap-manager \
  -v /etc/ssl/certs:/etc/ssl/certs:ro -p 3000:3000 \
  ghcr.io/netresearch/ldap-manager:latest \
  --ldap-server ldaps://dc1.example.com:636 \
  --base-dn DC=example,DC=com
```

## Documentation

Full documentation is available in [`docs/`](docs/):

- **[Documentation Index](docs/INDEX.md)** - Complete navigation with cross-references
- **[Installation Guide](docs/user-guide/installation.md)** - Setup and deployment
- **[Configuration Reference](docs/user-guide/configuration.md)** - All options
- **[Architecture Overview](docs/development/architecture.md)** - System design
- **[Development Setup](docs/development/setup.md)** - Local environment
- **[Contributing](docs/development/contributing.md)** - Code standards and workflow

## Accessibility

LDAP Manager's login page conforms to [WCAG 2.2](https://www.w3.org/TR/WCAG22/) Level AAA in *comfortable* density (the
default on touch devices, narrow viewports, and under `prefers-reduced-motion`). In *compact* density (the default on
desktop), the login page meets Level AA; all AAA success criteria are met except 2.5.5 Target Size (Enhanced), which is
a deliberate density-preference trade-off.

Conformance is enforced in CI by a contrast unit test (`internal/web/contrast_test.go`) and an axe-core AAA pass on
every E2E run (`internal/e2e/axe_test.go`). Additional routes will be brought under the same guarantee as they migrate
in subsequent slices.

The relationship graph view at `/graph` (and the `List | Graph` mode toggle on the user, group, and computer list pages)
meets WCAG 2.2 Level AA. An equivalent flat edge table is always rendered below the visual canvas, providing an
AAA-equivalent text alternative for every interaction and relationship the canvas displays. The graph pages are covered
by the same axe-core ratchet (`internal/e2e/axe_graph_test.go`).

## Contributing

Contributions welcome! Please open a Pull Request.

This project uses [Conventional Commits](https://www.conventionalcommits.org/) and formats code with `gofumpt` + `goimports`.

## License

[MIT](LICENSE)
