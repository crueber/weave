<p align="center">
  <img src="docs/social-preview.png" alt="Weave — The board your team works, including the agents" width="860">
</p>
<p align="center"><b>The project management board your whole team can work, including the agents.</b></p>
<p align="center">Run it standalone as a native desktop app, or self-host one small server for your team. A calm, fast board for people, and a first-class CLI and MCP connector for AI agents.</p>
<p align="center"><a href="https://crueber.github.io/weave/">Website: crueber.github.io/weave</a></p>

<p align="center">
  <a href="#identity-provider-setup-oidc-is-the-only-way-to-sign-in"><img src="docs/badges/auth.svg" alt="Sign-in: OpenID Connect required"></a>
  <a href="#configuration"><img src="docs/badges/database.svg" alt="Database: SQLite, built in"></a>
  <a href="#install"><img src="docs/badges/deploy.svg" alt="Deploy: one container, one replica"></a>
  <a href="#agent-install"><img src="docs/badges/cli.svg" alt="CLI: Linux, macOS, Windows"></a>
  <a href="#agent-install"><img src="docs/badges/agents.svg" alt="Agents: CLI + Agent Skill"></a>
  <a href="docs/DESIGN.md"><img src="docs/badges/stack.svg" alt="Built with Go and HTMX"></a>
</p>

<p align="center">
  <a href="docs/demo.webm"><img src="docs/demo.webp" alt="Weave demo (52 seconds): a board with its Inbox, icon labels, WIP limits and Blocked badges, dragging an idea onto the board, the card sheet with card links and tables, keyboard shortcuts, one card on a second board, live notifications, the project pulse and calendar, a public read-only project link, Connect an agent, the dark theme and a phone view" width="860"></a><br>
  <a href="docs/demo.webm"><b>&#9654; Watch the 52-second demo</b></a>
</p>

## Desktop app (standalone)

Want Weave on your own machine with **no external server, no Docker, and no identity provider**? Download the native desktop app from **[GitHub Releases](https://github.com/crueber/weave/releases/latest)**:

- **macOS**: `.dmg`
- **Windows**: `-setup.exe`
- **Linux**: `.AppImage` or `.deb`

Or, if you have the Go binary built from source, run `weave desktop` to launch standalone mode in your default browser.

- **Zero setup**: SQLite is built in, and on first launch a local passthrough OIDC provider signs you in automatically using your OS account display name (still using Weave's real OIDC flow — zero local password backdoors).
- **Stable local port for agents**: Weave picks and persists a 5-digit loopback port across restarts (`<dataDir>/desktop.port`, or set `WEAVE_DESKTOP_PORT`), so local CLI tools and AI agents (`weave mcp`, `weave listen`) keep working cleanly.
- **Automatic updates**: Checks [GitHub Releases](https://github.com/crueber/weave/releases/latest) daily and verifies updates with an Ed25519 signature (manage or trigger checks in **Settings > Updates**).

## Start with Docker (team / self-hosted server)

For a shared team deployment, a ready-made image is published to **[GitHub Packages](https://github.com/crueber/weave/pkgs/container/weave)** (`latest`, `sha-…`, `vX.Y.Z`). No clone, no build:

```sh
mkdir weave && cd weave
curl -fsSLO https://raw.githubusercontent.com/crueber/weave/main/docker-compose.prod.yml
curl -fsSLO https://raw.githubusercontent.com/crueber/weave/main/.env.example
cp .env.example .env
# edit .env: WEAVE_SECRET_KEY, WEAVE_BASE_URL and the three WEAVE_OIDC_* values
docker compose -f docker-compose.prod.yml up -d
```

Open `WEAVE_BASE_URL` and sign in. That is the install; the only setup left is your identity provider — OIDC is the only way to sign in ([below](#identity-provider-setup-oidc-is-the-only-way-to-sign-in)). Data lives in the `weave-data` volume. Run **one replica**.

Pin a release with `WEAVE_TAG=v0.7.1` (or pull it yourself: `docker pull ghcr.io/crueber/weave:latest`). The published image is `linux/amd64`; build from source for other architectures. Set `WEAVE_IMAGE` to pull the same image from another registry.

## What it does

- **Views**: board, list, grid, calendar and map. Month, day and completed-agenda calendars with due-versus-closed deltas. WIP limits, auto-close and auto-archive.
- **Projects and boards that belong to people.** Managers run their own; admins run the instance and see only what they belong to. Share a project read-only at `/p/<slug>`, with per-board opt-out.
- **Cards that hold real work**: labels, checklists, comments, attachments, custom fields, time tracking, recurring cards, templates, one card on several boards, an Inbox for drafts.
- **Live**: notification bell, project activity tray, email and chat services, signed webhooks with retries.
- **Agents as teammates**: CLI, agent skill and MCP; claims are leases; `weave listen` resumes where it stopped.

Full feature list: [docs/FEATURES.md](docs/FEATURES.md).

## Install

### Docker Compose

The two-file quickstart above is the supported path.

- Upgrade: `docker compose -f docker-compose.prod.yml pull && docker compose -f docker-compose.prod.yml up -d`.
- State: the `weave-data` volume holds `weave.db` and `files/`.
- Health: the container has a `HEALTHCHECK`; `GET /healthz` and `weave healthcheck` are the probes.
- TLS: put a reverse proxy in front, set `WEAVE_BASE_URL` to the public URL and `WEAVE_TRUST_PROXY=true`.
- **One replica only**: realtime uses an in-process hub and SQLite is single-writer.
- Build the image yourself instead: `docker compose up -d --build` (uses `docker-compose.yml`).

### From source

```sh
make build

# Standalone desktop mode (opens in your default browser, no IdP needed)
./weave desktop

# Team / self-hosted server mode
WEAVE_SECRET_KEY=$(openssl rand -hex 32) WEAVE_BASE_URL=https://weave.example.com \
WEAVE_OIDC_ISSUER=https://idp.example.com WEAVE_OIDC_CLIENT_ID=weave WEAVE_OIDC_CLIENT_SECRET=... \
./weave serve
```

Needs Go 1.27. The same binary is the standalone launcher, the team server, and the CLI.

### CLI

Install `install.sh` / `install.ps1` from [releases](https://github.com/crueber/weave/releases/latest) (Linux, macOS, Windows), or `make cli`. Guide: [docs/CLI.md](docs/CLI.md).

## Identity provider setup (OIDC is the only way to sign in)

There are no local passwords. Register an OIDC application with redirect URI `<WEAVE_BASE_URL>/auth/oidc/callback` and set `WEAVE_OIDC_ISSUER`, `WEAVE_OIDC_CLIENT_ID`, `WEAVE_OIDC_CLIENT_SECRET` and `WEAVE_BASE_URL`.

The IdP must expose a `groups` claim: `weave-admins`, `weave-users`, `weave-workers`, `weave-guests`, and `weave-team-<name>` for teams.

- Roles apply on every sign-in; the highest wins (admin > boardUser > worker > guest). No role group means boardUser, unless `WEAVE_OIDC_REQUIRE_GROUP=true`.
- **Admins run the instance, not other people's work**: users, groups, SSO, settings, backup, webhooks, agent accounts and orphaned-project recovery — with no access to projects or boards they do not belong to.
- No IdP yet? [Passage](https://github.com/crueber/passage) is a small self-hosted OIDC provider that issues the claims Weave needs.
- First API key, on the server host (never over HTTP): `docker compose exec weave weave admin mint-key --email you@example.com --role admin`.
- Identity moved? `weave user relink USER_ID` or `/admin/users`. Orphaned projects are recoverable at `/admin/orphans`. Details: [docs/MAINTENANCE.md](docs/MAINTENANCE.md).

### API keys

Each person creates keys under **Settings > API key** — one per tool, optional expiry. A key acts with its owner's current role. Agents have their own accounts, created by board owners in **Board settings > Agents** and managed under `/admin/agents`.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `WEAVE_BASE_URL` | `http://localhost:8080` | public URL; OIDC redirect and links |
| `WEAVE_SECRET_KEY` | — | required; `openssl rand -hex 32` |
| `WEAVE_OIDC_ISSUER` / `_CLIENT_ID` / `_CLIENT_SECRET` | — | required OIDC application |
| `WEAVE_DATA_DIR` | `/data` | SQLite database and files |
| `WEAVE_ADDR` | `:8080` | listen address |
| `WEAVE_TRUST_PROXY` | `false` | trust `X-Forwarded-*` behind a proxy |
| `WEAVE_SESSION_HOURS` | `24` | session lifetime |
| `WEAVE_MAX_PROJECT_DEPTH` | `3` | how deep projects may nest inside projects (a top-level project is depth 1, so 3 allows two levels under it); `0` = off, the hard ceiling of 20 stays |
| `WEAVE_MCP_MAX_RESULT` | `65536` | bytes of one `/mcp` tool result before it is cut with a marker (`0` = off) |
| `WEAVE_MCP_MAX_BASE64_MB` | `2` | largest `contentBase64` upload over `/mcp` |
| `WEAVE_MCP_MAX_DOWNLOAD_MB` | `2` | largest file returned inline over `/mcp` (`0` refuses inline downloads) |
| `WEAVE_MCP_MAX_BODY_MB` | `8` | request body cap of `/mcp` |
| `WEAVE_MCP_MAX_WAITS` | `4` | concurrent `weave_wait` long-polls per user (`0` = off) |
| `WEAVE_MCP_MAX_WAITS_TOTAL` | `200` | concurrent `weave_wait` long-polls across all users (`0` = off) |
| `WEAVE_RATE_LIMIT_MCP` | `600` | `/mcp` tool calls per minute per user (`0` = off) |
| `WEAVE_MCP_OAUTH` | `on` | `0`/`off` turns the OAuth server for `/mcp` off (API keys keep working) |
| `WEAVE_OAUTH_ACCESS_MINUTES` | `60` | OAuth access-token lifetime |
| `WEAVE_OAUTH_REFRESH_DAYS` | `30` | OAuth refresh-token lifetime (sliding: renewed on every refresh) |
| `WEAVE_OAUTH_CLIENT_TTL_HOURS` | `24` | registered OAuth clients that never reached consent expire after this |
| `WEAVE_OAUTH_MAX_CLIENTS` | `5000` | cap on never-used OAuth client registrations (the oldest are evicted at the cap; clients with a grant never are) (`0` = off) |
| `WEAVE_RATE_LIMIT_OAUTH` | `60` | OAuth authorize/register/token/revoke requests per minute per client IP (`0` = off) |
| `WEAVE_RATE_LIMIT_OAUTH_REGISTER` | `10` | OAuth client registrations per minute per client IP, burst 5 (`0` = off); behind a reverse proxy set `WEAVE_TRUST_PROXY=true` so this is per real client IP |
| `WEAVE_RATE_LIMIT_PUBLIC_INBOX` | `30` | `/submit/{token}` and `/public/inbox/{token}` requests per minute per client IP (`0` = off) |
| `WEAVE_PUBLIC_INBOX_BOARD_HOURLY_CAP` | `60` | server-wide max public inbox submissions per board per hour (`0` = off) |
| `WEAVE_PUBLIC_INBOX_MAX_DRAFTS` | `500` | max open Inbox drafts allowed per board before rejecting anonymous submissions (`0` = off) |
| `WEAVE_TIMEZONE` | `TZ` / UTC | default calendar timezone |
| `WEAVE_DESKTOP_PORT` | `<dataDir>/desktop.port` | persistent 5-digit loopback port override for standalone desktop mode |

Every setting (SMTP, limits, HSTS, notification policy, agent prompts, …): [.env.example](.env.example) and **Admin > Configuration**.

## Operations

- **Admin console** (`/admin`): users, groups, SSO, settings, backup download, orphaned projects.
- **Backup**: `weave admin backup -o weave-backup.db` gives a consistent SQLite snapshot; copy `/data/files` separately. Restore with the service stopped.
- **Upgrade**: pull the new image and `up -d`; migrations run automatically.
- **Health**: `GET /healthz`, or `weave healthcheck` inside the container.

## Agent install

```sh
weave login --url https://weave.example.com --token wk_...     # the agent account's key
weave skill install                                            # teach coding agents on this machine
weave listen --board Product --list Ready --claim --ttl 15m    # hear work, claim it
weave agent run --board Product --listen Ready --done-list Review -- ./handle.sh
```

Create the agent account first (Board settings > Agents). A column's name and description are the brief. Read [docs/AGENTS.md](docs/AGENTS.md), [docs/CLI.md](docs/CLI.md) and `weave mcp` for the MCP connector.

## Screens

| | |
|---|---|
| ![board light](docs/screenshots/board-light.png) | ![board dark](docs/screenshots/board-dark.png) |
| ![calendar](docs/screenshots/calendar-light.png) | ![project calendar](docs/screenshots/project-calendar-light.png) |
| ![public project](docs/screenshots/public-project-light.png) | ![live activity](docs/screenshots/live-tray-dark.png) |
| ![label groups and icons](docs/screenshots/labels-settings-light.png) | ![standalone public inbox](docs/screenshots/public-inbox-light.png) |

More screens, light and dark, on the [website](https://crueber.github.io/weave/#screens).

## Status and limits

- **One replica only**; SQLite and the in-process event hub (or single-user standalone desktop mode).
- **OIDC only**; no local passwords — standalone desktop mode uses a local passthrough loopback OIDC provider automatically using your OS account display name, while team/server deployments use your identity provider.
- Standalone desktop builds (`.dmg`, `-setup.exe`, `.AppImage` / `.deb`) are published on [GitHub Releases](https://github.com/crueber/weave/releases/latest) for macOS, Windows, and Linux. OIDC and SMTP are verified against fakes; `install.ps1` has not been run on Windows, and the macOS/Windows binaries are built in CI without interactive GUI tests.
- PDF export is print-ready HTML unless `WEAVE_PDF_CMD` is set; the map is a coordinate plot with OpenStreetMap links.
- Board colour changes do not live-update other open tabs; generated avatars appear only in the navbar.

## Development

```sh
make test          # go vet + go test (including generated-skill freshness)
make skill         # regenerate the agent skill and CLI snapshot after op changes
make e2e           # CLI end-to-end against a running server (WEAVE_URL + admin token)
```

Architecture: [docs/DESIGN.md](docs/DESIGN.md) · features: [docs/FEATURES.md](docs/FEATURES.md) · webhooks: [docs/WEBHOOKS.md](docs/WEBHOOKS.md) · design system: [docs/DESIGN-SYSTEM.md](docs/DESIGN-SYSTEM.md) · maintenance and releases: [docs/MAINTENANCE.md](docs/MAINTENANCE.md).

## License

[MIT](LICENSE) © Christopher Rueber · [Code of Conduct](CODE_OF_CONDUCT.md)
