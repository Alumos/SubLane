<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="brand/logos/lockup-white.svg">
    <img src="brand/logos/lockup-black.svg" alt="SubLane" width="420">
  </picture>
</h1>

<p align="center">
  <strong>Alumos/SubLane</strong> · A self-hosted AI gateway for subscriptions, API channels, and team usage
</p>

<p align="center">
  <a href="README.zh-CN.md">简体中文</a> · <a href="#quick-start">Quick start</a> · <a href="https://github.com/Alumos/SubLane/releases/latest">Latest release</a> · <a href="#screenshots">Screenshots</a>
</p>

SubLane brings Codex, Claude, and other subscriptions together with metered API channels behind one gateway. Administrators isolate teams in workspaces and use resource groups to set model access, routing rules, and budgets. SubLane encrypts upstream credentials so members only need the gateway URL and a personal API key.

This is an independently maintained fork of [murongg/SubLane](https://github.com/murongg/SubLane). For example, `v0.22.0-revised.3` is the third revision of this fork based on upstream `v0.22.0`.

## What this fork adds

| Task | What you can do |
| --- | --- |
| Migrate accounts | Preview and select accounts from Codex `auth.json`, CLIProxyAPI (CPA) JSON files, or Sub2API exports. SubLane can use a valid `refresh_token` through the selected proxy to obtain a missing `access_token`. Review results for each entry. |
| Continue a conversation | Let a resource group switch accounts within the same provider. Optional session stickiness helps requests without an explicit session ID and subagents reuse a previous account. |
| Manage client fingerprints | Learn, edit, or reset fingerprints per Codex or Claude account. Configure Codex device and session IDs, or enable the Claude Code TLS fingerprint and specify allowed exit regions for Claude. |
| Connect Claude | Paste `code#state` or the full OAuth callback URL. View reset card counts, status, and expiry in SubLane and redeem cards manually on Claude’s usage page. |
| Troubleshoot proxy routing | Import node links or Clash/mihomo YAML. Check Claude and ChatGPT exit IPs, regions, and latency separately. Request an IP reputation report or export routing rules for both services. |
| Generate and edit images with Codex | Allow specific `gpt-image-*` models in a group and price image input and output separately. Both endpoints accept JSON. Edits also support multipart file uploads. |
| Review usage and costs | Break down usage by API key and account. See lifetime requests, tokens, and estimated USD cost per key even without an allowance. Sync the price catalog on demand and let allowances pick up prices for new models. |
| Maintain workspaces | Rename workspaces and, as the owner, delete a non-default workspace. Rename an API channel or rotate its key in place while keeping its group assignments and request history. |

## Quick start

### Install

You’ll need Bash, curl, jq, `sha256sum` or `shasum`, and either `ss` or `lsof` for the port check. Run the release installer and choose Docker Compose or a Linux binary. Binary installs require a working systemd user manager.

```sh
curl -fsSL https://github.com/Alumos/SubLane/releases/latest/download/install.sh | bash
```

The installer defaults to `./sublane` and <http://127.0.0.1:8080>. Docker Compose uses `ghcr.io/alumos/sublane` and a named volume mounted at `/data`.

### Make your first request

1. Open the URL printed by the installer, create the administrator account, and name your first workspace.
2. Authorize or import an account under **Subscription accounts**, or enter an upstream URL and API key under **API channels**. Verify the connection and check the model catalog.
3. Under **Resource groups**, create an enabled group and add the verified resource. To share it with regular members, grant them access under **Members**.
4. Under **API keys**, create a personal key for the group. Use its configuration guide to connect a client, or import the settings into CC Switch.

Set `SUBLANE_KEY` in your shell to your personal gateway key, then list the models available to that key.

```sh
curl -fsS http://127.0.0.1:8080/v1/models \
  -H "Authorization: Bearer $SUBLANE_KEY"
```

In your client, select a text model from the list and send a message. Open **Your requests** to check the result, time to first output, and routing decision.

## How a resource group selects an account

Suppose a group contains two Codex subscriptions and a metered API channel. With the dashboard defaults, a portable conversation can move to the other eligible Codex account when the first runs out of quota. If both subscriptions are unavailable, the gateway returns an error. To let new requests use the paid channel, enable API fallback or choose **API channels first**.

| Setting | New group default | When it applies |
| --- | --- | --- |
| Switch accounts when one becomes unavailable | On | For portable Responses and Claude Messages conversations, try another eligible account from the same provider in the group if the original runs out of quota, enters a cooldown of at least five minutes, needs reauthorization, is disabled, or leaves the group. |
| Session stickiness | Off | Requests without an explicit session ID can use client metadata or the first message to prefer a previous account. Subagents can prefer their parent’s account. |
| Allow API fallback when subscriptions are unavailable | Off | Applies to mixed groups that prefer subscriptions. API-only groups use their selected channels directly. |

On a switch, the gateway keeps visible messages and tool calls and filters out the previous account’s encrypted reasoning state. Requests that reference provider-held state such as `previous_response_id` still require the original account. Short cooldowns and full concurrency slots also preserve the binding.

## Providers, client APIs, and usage

**Subscriptions** include Codex, Claude, Antigravity, Grok Build, GitHub Copilot, and Google AI Ultra. To enable Google AI Ultra, set `SUBLANE_GOOGLE_ULTRA_CLIENT_ID`, `SUBLANE_GOOGLE_ULTRA_CLIENT_SECRET`, and `SUBLANE_GOOGLE_ULTRA_CLIENT_VERSION` together.

**API channels** support OpenAI Chat Completions, Responses, Anthropic Messages, and Gemini upstream protocols through platform presets or a custom base URL. OpenCode Go channels on the official endpoint also show five-hour, weekly, and monthly usage windows and reset times.

| Client API | Paths | Details |
| --- | --- | --- |
| OpenAI | `/v1/responses`, `/v1/chat/completions` | HTTP and SSE, plus WebSocket for Responses. |
| Responses compaction | `/v1/responses/compact` | Codex subscriptions only. |
| OpenAI Images | `/v1/images/generations`, `/v1/images/edits` | Codex subscriptions only. Returns complete images. |
| Anthropic | `/v1/messages`, `/v1/messages/count_tokens` | Accepts the personal key in `x-api-key`. |
| Gemini | `/v1beta/models/{model}:generateContent`, `/v1beta/models/{model}:streamGenerateContent` | Accepts the personal key in `x-goog-api-key`. |

**Equivalent spend** estimates USD cost using current catalog prices. Syncing prices can change estimates for past usage. When a key flags unpriced models, the total covers only priced usage. Refer to the provider’s bill for actual charges. Administrators can separately set per-member request rates, concurrency limits, and token or USD allowances.

## Deployment and upgrades

Linux amd64 and arm64 images bundle meowx-core. It starts on demand for nodes such as VLESS, VMess, Trojan, Hysteria2, Miu v3, XWAN, and Naive. For standalone installations, set `SUBLANE_MIHOMO_BIN` to the core executable’s path. HTTP, HTTPS, SOCKS5, and SOCKS5H proxies work directly.

The installer and dashboard both check [Alumos/SubLane releases](https://github.com/Alumos/SubLane/releases) for updates. Export and verify a backup first. If you used the installer with the default directory, run this command from the parent of `sublane`.

```sh
curl -fsSL https://github.com/Alumos/SubLane/releases/latest/download/install.sh | bash -s -- --update --dir ./sublane
```

On supported Linux hosts, add `--enable-updates` during installation or upgrade to enable **System settings → Software updates** through a separate systemd user service.

## Screenshots

These previews use sample data from the read-only demo. Select an image to view it at full size.

| Workspace overview | Subscription accounts | Team usage |
| --- | --- | --- |
| [<img src="docs/assets/screenshots/overview-en-light.png" alt="Workspace overview with request statistics, usage trends and an activity heatmap" width="220">](docs/assets/screenshots/overview-en-light.png) | [<img src="docs/assets/screenshots/accounts-en-light.png" alt="Subscription accounts with quota snapshots, verification status and concurrency" width="220">](docs/assets/screenshots/accounts-en-light.png) | [<img src="docs/assets/screenshots/usage-en-light.png" alt="Team usage with request statistics, token totals and an activity heatmap" width="220">](docs/assets/screenshots/usage-en-light.png) |

## Local development

The Go service embeds the React dashboard and stores data in SQLite. For development, use Go 1.26.10+, Node.js 24, and pnpm 9.12.2.

```sh
git clone https://github.com/Alumos/SubLane.git
cd SubLane
make setup
make dev
```

Open <http://127.0.0.1:5173>. To browse sample data, start with `SUBLANE_DEMO=true make dev` and select **Explore demo** on the login page. Run `make check` for checks, tests, and a production build.

## Resources

- [Fork releases](https://github.com/Alumos/SubLane/releases) · [Installer](scripts/install.sh) · [Docker Compose](docker.compose.yaml)
- Upstream guides · [Backup and restore](https://sublane.dev/docs/backup) · [Client protocols](https://sublane.dev/docs/protocols) · [Resource allowances](https://sublane.dev/docs/allocations) · [Architecture](https://sublane.dev/docs/architecture)
- [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [Brand materials](brand/README.md)

SubLane is licensed under [AGPL-3.0-only](LICENSE). See [third-party notices](THIRD_PARTY_NOTICES.md) for dependencies and adapted components.
