# cmdcode2api

`cmdcode2api` is a small OpenAI-compatible gateway for [Command Code](https://commandcode.ai/). OpenAI-style clients call the familiar `/v1/chat/completions` and `/v1/models` endpoints, and the gateway forwards requests to Command Code — rotating across multiple accounts, tracking usage, and serving a built-in admin WebUI.

## Features

- OpenAI-compatible `POST /v1/chat/completions` (streaming and non-streaming) and `GET /v1/models` (filtered by config exposure rules and the all-enabled-accounts plan intersection, with 15-minute ETag/`304` catalog refresh)
- Anthropic-compatible `POST /v1/messages` (streaming and non-streaming), usable from Claude Code and the Anthropic SDKs
- Web tool endpoints `POST /v1/web-search` and `POST /v1/web-fetch` bridged to Command Code with multi-account failover
- Multiple Command Code accounts with quota-aware load balancing and automatic failover (`401`/`403`/`429`/5xx), including per-account 429 cooldown
- Multiple local client API keys with per-key request and token accounting
- Command Code quota dashboard: 5-hour / weekly / estimated monthly progress bars, credit balances, plan and billing period, refreshed in the background every 5 minutes; a collapsible per-account tracker estimates each boosted model's remaining USD allowance from the official per-model allowance table
- Embedded single-file WebUI: usage dashboard, account/key management, model exposure editor, live settings, and log tail
- Browser OAuth helper for obtaining a Command Code API key (CLI or WebUI); each OAuth run adds an account
- Local bearer-token auth for clients, separate admin password for the WebUI
- Usage counters (global, per-account, per-client-key) and cached quota snapshots persisted to `usage.json`
- Multimodal image input: base64 `image_url`, string-form `image_url`, `input_image`, and Anthropic `image` blocks, converted to Command Code image blocks; CORS enabled for local UI clients
- `GET /health` and `GET /usage` endpoints

## Quick start

```bash
go build -o cmdcode2api ./cmd/cmdcode2api
./cmdcode2api
```

The first start writes `config.yaml` in the working directory and prints the generated client key and WebUI admin password once. Add a Command Code account (next section), then point any OpenAI client at the gateway:

```bash
curl http://localhost:11434/v1/chat/completions \
  -H "Authorization: Bearer <local-api-key>" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek/deepseek-v4-flash",
    "messages": [
      {"role": "user", "content": "Hello"}
    ],
    "stream": false
  }'
```

The server starts fine with zero accounts — the WebUI, client keys, and settings all work, and chat requests return `503 no_accounts` until one is added. Adding the first account from the WebUI fetches the model catalog immediately.

## Docker

Prebuilt multi-arch images are published to GHCR by CI on every master push (`latest`) and every `v*` tag. `config.yaml` and `usage.json` live in the `/data` volume:

```bash
docker run -d --name cmdcode2api -p 11434:11434 -v cmdcode2api-data:/data ghcr.io/peach0x33a/cmdcode2api:latest
```

A ready-to-copy Compose file is provided as `docker-compose.example.yml`:

```bash
cp docker-compose.example.yml docker-compose.yml
docker compose up -d
```

With an empty data directory the first start generates `config.yaml`, prints the client key and admin password once (`docker compose logs`), and then serves. To build the image locally, use `docker build -t cmdcode2api .` (add `--build-arg INSTALL_KIRO_CLI=false` to leave out `kiro-cli`, see [Kiro backend](#kiro-backend-experimental)) — networks that cannot reach proxy.golang.org can pass `--build-arg GOPROXY=https://goproxy.cn,direct`.

### Automated deploy to a VPS

CI can publish the image to GHCR and then SSH into a VPS to `docker compose pull && up -d` automatically on every `develop` push and `v*` tag. See [`docs/DEPLOY.md`](docs/DEPLOY.md) for the required GitHub secrets and the one-time VPS setup.

## Adding Command Code accounts

### WebUI (simplest)

Open `/webui`, go to the **Accounts** tab, and paste a Command Code API key. This works regardless of container networking or SSH access.

The Accounts tab can also run the OAuth flow. It uses the server's local `127.0.0.1:5959-5968` callback ports, which works out of the box when the browser runs on the same machine. When it does not — remote or containerized deployments, or a browser that cannot reach that port — the Command Code page cannot hand the credential back automatically. In that case the page stops on a URL carrying the credential in its query string (`?apiKey=…&state=…`); paste that whole address-bar link into the **Callback link** field and submit it. The gateway parses the credential out of the link locally (it never fetches the URL), and the single-use state token still has to match the pending flow, so a forged link cannot inject an account.

### CLI OAuth

```bash
./cmdcode2api --oauth
```

The OAuth callback server always binds to `127.0.0.1:5959-5968` on the machine running the binary. Each successful flow appends one account to `config.yaml`; run `--oauth` again (e.g. with a different browser profile) to add more accounts, and re-authorizing an existing key is a no-op.

**Browser on the same machine** — open the printed authorization URL directly.

**Browser on a different machine** — forward a callback port over SSH and pass an explicit callback URL:

```bash
# local machine
ssh -L 5959:127.0.0.1:5959 user@server

# server
./cmdcode2api --oauth --oauth-callback http://localhost:5959/callback
```

### Inside a container

The callback server listens on `127.0.0.1:5959-5968` *inside the container*, so the browser must be able to reach that port in the container's network namespace:

```bash
# browser on the same machine: share the host network
docker compose run --rm --network host cmdcode2api --oauth

# browser on a different machine: forward the port over SSH first
ssh -L 5959:127.0.0.1:5959 user@server
docker compose run --rm --network host cmdcode2api --oauth \
  --oauth-callback http://localhost:5959/callback

# without Compose
docker run --rm -it --network host -v cmdcode2api-data:/data \
  ghcr.io/peach0x33a/cmdcode2api:latest --oauth
```

After authorizing, the account is appended to `/data/config.yaml` automatically; run `docker compose up -d` afterwards if the gateway is still stopped.

## Command-line flags

| Flag | Meaning |
| --- | --- |
| `--oauth` | Run the browser OAuth flow to obtain a Command Code API key |
| `--oauth-callback URL` | Explicit callback URL for `--oauth`, e.g. `http://localhost:5959/callback` |
| `--host HOST` | HTTP listen host override, e.g. `0.0.0.0` |
| `--port PORT` | HTTP listen port override |
| `--debug` | Print request bodies and all upstream SSE events to stderr |
| `--version` | Print the version and Go runtime version, then exit |

## Configuration

`config.yaml` lives in the working directory, is created automatically, and is ignored by git. Example shape:

```yaml
api_key: ccgw-generated-local-client-key
api_keys:
  - name: default
    key: ccgw-generated-local-client-key
  - name: my-agent
    key: ccgw-another-client-key
admin_password: kR7vBn2xQm9T
webui: true
disable_session_identity: false
commandcode:
  base_url: https://api.commandcode.ai
  accounts:
    - name: main
      api_key: your-command-code-api-key
      enabled: true
      pause_below_credits: 10
    - name: backup
      api_key: another-command-code-api-key
host: localhost
port: 11434
exclude_models:
  - gpt-
  - claude-
  - gemini-
```

Fields:

- `api_key` — legacy single local client key. Migrated into `api_keys` on load and cleared on save once the list is non-empty.
- `api_keys` — local bearer keys that clients use to call this gateway. Requests and token usage are tracked per key. Manage them in the WebUI; changes apply immediately and persist here.
- `admin_password` — password for the WebUI admin API. Generated on first start when empty and printed once.
- `webui` — set to `false` to disable serving the embedded WebUI and admin API entirely.
- `disable_session_identity` — when `true`, upstream requests omit `X-Session-Id`, `CommandCode-Session-Id` and the body `threadId` (generation and web-tool calls). Defaults to `false`. Per issue #21 reports and maintainer testing, disabling it may improve TPS on some routes, but may make requests easier to identify; cache hits are then decided by the upstream.
- `commandcode.accounts` — list of Command Code credentials. Requests rotate across enabled accounts (see below). The legacy single-key field `commandcode.api_key` is still accepted and migrated to a one-entry list on load.
- `commandcode.base_url` — Command Code API base URL.
- `host` — HTTP listen host. Defaults to `localhost`; use `0.0.0.0` to listen on all interfaces.
- `port` — HTTP listen port. Defaults to `11434`.
- `exclude_models` — model ID prefixes hidden from `/v1/models` and rejected by `/v1/chat/completions`. Maintained from the WebUI's Models tab, where the upstream catalog is shown with checkboxes.

New configs exclude `gpt-`, `claude-`, and `gemini-` by default. These prefixes match both plain model IDs such as `gpt-4` and provider-qualified IDs such as `openai/gpt-4` by checking the part after the final `/`. To make all models available, remove the entries or set `exclude_models: []`.

## Multi-account rotation

Each new conversation starts on the enabled account that has spent the least of its quota (the fullest of its 5-hour, daily and weekly windows and its monthly allowance, from the cached quota snapshot). Accounts within 10 percentage points of each other share new conversations round-robin. Later turns of the same conversation stay on the account that served it, keeping its prompt cache warm, for up to 6 hours after the last turn; the pin is kept in memory, so after a restart a conversation is placed again like a new one. When an account fails with `401`, `403`, `429`, or a 5xx, the request is retried with the next account automatically, and the conversation stays on the account that served it:

- A `429` puts the account into cooldown for the upstream `Retry-After` duration (60 seconds by default); cooldown accounts are skipped until they recover. If every enabled account is cooling down, the client receives `429 rate_limit_error` with the earliest recovery time.
- `pause_below_credits` parks an account while its remaining monthly credits are at or below that value (`0` disables it). The value is counted in plan credits, not USD — the same unit the quota bars show. Parked accounts are skipped and resume automatically once a quota refresh shows the balance recovered. If every enabled account is parked, the client receives `503 quota_paused`.
- `400`/`422` (bad request) and client-canceled contexts are not retried.
- Failover happens before any bytes are sent to the client; once a stream has started it is never replayed on another account.
- Per-account request/token counters persist in `usage.json`; error state, last error, and cooldown windows are runtime-only and visible in the WebUI.

## Kiro backend (experimental)

The gateway can also serve [Kiro](https://kiro.dev/) models by driving the official `kiro-cli` over the Agent Client Protocol (`kiro-cli acp`, JSON-RPC over stdio). Models are exposed as `kiro/<id>` next to the Command Code catalog. Enable it in `config.yaml`:

```yaml
kiro:
  enabled: true
  models: [auto, claude-sonnet-4.6]   # kiro-cli chat --list-models; default [auto]
  # binary: kiro-cli                  # path to kiro-cli, default from PATH
  # max_concurrent: 4                 # simultaneous kiro-cli processes
  # timeout_seconds: 1800             # per request, default 1800; also $KIRO_TIMEOUT_SECONDS
  # work_dir: /tmp                    # parent of per-request scratch dirs
  # home_dir: /tmp/cmdcode2api-kiro-home  # private HOME for kiro-cli (~420 MB); default $KIRO_HOME_DIR
  # prewarm: 1                        # kiro-cli sessions started ahead of requests; 0 turns the pool off
  # native_tools: true                # client tools via the gateway's MCP server; false = text emulation
  # trust_all_tools: false            # give Kiro its built-in tools, every permission approved (see below)
```

`KIRO_ENABLED=true` in the environment also enables it without touching `config.yaml` (the environment can enable but never disable). `KIRO_TIMEOUT_SECONDS` sets `timeout_seconds` when `config.yaml` leaves it unset. A request that runs past the limit ends with a `kiro_timeout` error (HTTP 504, or an SSE error event once streaming has started) instead of a generic `kiro_stream_error`. Kiro responses get their own write deadline (the limit plus 5 minutes), so the server's 600-second `WriteTimeout` does not cut a longer Kiro request first. Authenticate `kiro-cli` with the `KIRO_API_KEY` environment variable. `kiro-cli login` does not work here, because `kiro-cli` runs with the gateway's own private `HOME` (see below). The Docker image ships `kiro-cli` (pinned by the `KIRO_CLI_VERSION` build arg; `--build-arg INSTALL_KIRO_CLI=false` leaves it out), so a container only needs the key:

```bash
docker run -d -p 11434:11434 -v cmdcode2api-data:/data -e KIRO_API_KEY cmdcode2api
```

How it works and what it does not do:

- Models are addressed as `kiro/<id>`. Some clients read `kiro/auto` as provider `kiro` plus model `auto` and send only `auto`, so a bare Kiro id is also routed to Kiro when the Command Code catalog does not list it. Command Code keeps any name both backends offer, and nothing bare is routed before the catalog has loaded.

- Each request uses one `kiro-cli acp --agent-engine v3` process with an empty scratch directory as its working directory, runs one prompt turn, and kills the process. Every session is switched to a custom agent with no tools, MCP servers or resources before prompting. If the switch is not confirmed, the request fails with `502` instead of running Kiro's default agent.
- Starting `kiro-cli` and opening a session takes ~3.5 s before the prompt can be sent, and more on a small VPS. A warm pool hides this: `prewarm` (default `1`) sessions are started ahead of requests and on gateway startup, and each is replaced as soon as it is used. A session is still used for exactly one request. Idle sessions are replaced after 10 minutes. Each one is a resident `kiro-cli` process of roughly 350–400 MB, so raise `prewarm` only for bursts of parallel requests. Requests that find the pool empty start their own session, as before. Because `kiro-cli` reads agent files only when it starts, pooled sessions share one fixed agent (`cmdcode2api-pool`). The client's system messages are therefore sent at the top of the prompt in a `<system_instructions>` block, and the model is switched per session. With `prewarm: 0`, each request instead writes its own agent carrying the model and the system messages as its prompt.
- This matters because Kiro's default v3 agent runs shell commands it considers read-only (such as `whoami`) without asking for permission. Every permission request is still rejected as a second layer of defense.
- `trust_all_tools: true` (or `KIRO_TRUST_ALL_TOOLS=true`; the environment can only turn it on) is the gateway's `kiro-cli --trust-all-tools`. Agents get every tool (`tools: ["*"]`, including shell, file read/write and web fetch) and every permission request is approved. Kiro then acts on its own inside the turn, for example reading a repository or a web page before answering, instead of replying that it was refused. Those tool calls are not returned to the client; only the answer is. **The tools run on the gateway host** (in the container with Docker), with the per-request scratch directory as the working directory, for anyone holding a client key. Shell commands can still reach the rest of the filesystem and the network, so turn this on only for trusted clients. Startup logs a `[WARN]` line while it is on. When a request carries client `tools` (native mode, the default), those take precedence: that turn's agent gets only the client's tools and no built-in ones, so file and shell work happens in the client's workspace rather than on the gateway host. Built-in tools are used only for requests without `tools`, or with `native_tools: false`.
- `kiro-cli` runs with a private `HOME` (`home_dir`) shared by all requests, which keeps the host's `~/.kiro` (MCP servers, skills, steering) out of gateway sessions. The first launch unpacks a ~420 MB runtime there and takes a few seconds longer. The Docker image sets `KIRO_HOME_DIR=/data/kiro-home`, so the runtime stays on the data volume and a redeploy does not unpack it again. Auto-update is turned off in that `HOME`, and session and log entries older than an hour are pruned.
- The other OpenAI `messages` are replayed into a single text prompt, since an ACP session starts with no history.
- Each turn's latency breakdown is logged: `[KIRO] ... warm=true queue=0ms start=0ms session=0ms ttft=1887ms total=1934ms`. `queue` is time spent waiting for a `max_concurrent` slot, `start` and `session` are process and session startup (zero for a warm session), and `ttft` is the time to the first token.
- Text content only: image content and `n > 1` are rejected with `400`.
- Client `tools` use Kiro's **native tool calling** by default (`native_tools`, or `KIRO_NATIVE_TOOLS=false` to turn it off):
  - The gateway serves the request's tools as an MCP server on a loopback-only listener (`127.0.0.1`, random port, a token per turn) and passes it to the session. The session's agent may use only that server; Kiro's built-in shell and file tools stay off. Permission requests are approved only for this server's tools.
  - When the model calls a tool, the MCP call is held open, the response ends with that call as OpenAI `tool_calls` (`finish_reason: "tool_calls"`), and the turn is parked under the call's id. When the client sends the result as a `tool` message with that `tool_call_id`, the gateway answers the held call and Kiro continues the same session. Later agent steps therefore send only the tool result: no history replay and no process startup.
  - Kiro runs parallel tool calls one at a time, so each response carries one call.
  - A parked turn waits up to 10 minutes for the result and holds one `kiro-cli` process. At most 16 are parked; beyond that the oldest is ended. Parked turns live in memory only. A tool result that matches no parked turn (expired, gateway restarted, history edited) starts a new turn from the replayed transcript, so the loop continues, just with a startup.
  - Measured on a local loop of 6 steps (5 tool calls): the first step took ~9.7 s, including session startup; each following step took 0.2–2.9 s.
- With `native_tools: false`, client `tools` are emulated in text instead. The tool catalog (after `tool_choice`) and a call format are added to the agent prompt. The model ends its reply with a `<tool_calls>[{"name": ..., "arguments": {...}}]</tool_calls>` block, and the gateway turns it into OpenAI `tool_calls` with `finish_reason: "tool_calls"`, streamed or not. The block never reaches the client as text. Earlier tool calls and `tool` results are replayed into the transcript in the same format. A block that does not parse, or that names a tool that was not offered, is returned as plain content. `tool_choice: "required"` or a named function is passed to the model as an instruction only, so a reply can still come back without a call. That case is logged.
- Kiro bills credits rather than tokens, so `usage` is always zero and only the request count is recorded. Credits per turn are written to the log (`[KIRO] ... credits=0.0123`). Kiro requests are not part of the Command Code account rotation, quota, or WebUI.
- `kiro-cli` 3.x needs glibc 2.26 or newer, which is why the runtime image is Debian-based.

The WebUI Overview tab shows a **Kiro backend** card with this status (see `GET /admin/api/kiro`).

Errors use the OpenAI shape: `503 kiro_unavailable` (binary missing), `503 kiro_auth_required` (`KIRO_API_KEY` missing or invalid), `502 kiro_exited` / `kiro_error` (agent failure).

## Client keys

`api_keys` holds the bearer keys clients use to call this gateway; different clients can each use their own key:

- Create keys in the WebUI's **Keys** tab — values are always server-generated (`ccgw-` prefix) and never accepted from input; keys can be enabled/disabled, copied, and deleted.
- Each key gets independent request and token counters, persisted in `usage.json` under `client_keys` and visible at `/usage`.
- Keys are masked in the list; reveal or copy them on demand — the full value is shown once at creation and available via the reveal endpoint.
- The legacy single `api_key` field keeps working and migrates to one key named `default` on load.

## WebUI

With `webui` enabled (the default), the binary serves an embedded single-file admin interface under `/webui` (the root path stays free for the API):

```text
http://localhost:11434/webui
```

Log in with the server address and `admin_password`. The same `internal/web/index.html` can also be opened directly in a browser and pointed at any running instance.

Tabs:

- **Overview** — version, uptime, listen address, usage counters, account/key/model summaries, and a quota sync summary (synced / exceeded / low-balance accounts, last refresh)
- **Accounts** — add (paste a key, or run OAuth and paste the redirect link when the browser cannot reach the server), edit name/key, enable/disable, connectivity test, quota refresh, delete; per-account requests, tokens, errors, cooldown state, last error, quota, and a collapsible **Available Models (N)** pill list showing models allowed for that account's plan/credits. OAuth-added accounts are named after the Command Code user automatically
- **Models** — checkbox list of upstream models with metadata badges (`Go`/`Pro`/`Max`/`Ultra`/`Extra`, `Vision`, `Thinking`, `ZDR`, `Hidden`) and an info banner when the all-accounts plan intersection filters `/v1/models`; checked = exposed via `/v1/models` and callable, unchecked = hidden. This is the editor for `exclude_models` and applies live. The catalog is fetched at startup and re-fetched automatically every 15 minutes; a **Refresh models** button re-fetches on demand so newly released upstream models appear without a restart
- **Keys** — create local client API keys, enable/disable, copy, delete; per-key usage (see [Client keys](#client-keys))
- **Settings** — edit `base_url` (live), `host`/`port`/`webui` (persisted, applied on restart), and change the admin password (requires the current password; every existing admin session is kicked afterwards)
- **Logs** — tail of the in-memory log ring (last 500 lines)

Changes to accounts and settings are written back to `config.yaml` immediately — no restart needed.

Security notes: admin authentication is rate limited per source IP (5 failed attempts in 10 minutes locks the source out for 15 minutes), responses carry hardening headers (CSP, `X-Frame-Options: DENY`, `nosniff`, `Referrer-Policy: no-referrer`) and are never cached, and the login form supports password managers (Bitwarden et al.). "Remember password" keeps the credential in `localStorage`; unchecked, it lives in `sessionStorage` and dies with the tab.

### Quota dashboard

The Accounts tab shows each account's Command Code quota, read with the same API key from the undocumented `/alpha/*` endpoints (`whoami`, `billing/credits`, `billing/subscriptions`, `usage/summary`):

- **5-hour** and **weekly** bars come straight from the upstream `windowLimits` objects. Bars grade amber at ≥50% used, heavier amber at ≥75%, and red at ≥90%.
- **Monthly** is *derived*: the API exposes no monthly window, so the cap is the observed allowance, `remaining credits + billing-period spend`. Command Code scales the credit windows and the monthly allowance per model, so this follows the model actually in use instead of a hardcoded dollar figure. When the usage aggregate is unavailable the UI falls back to the community CLI's plan mapping (`individual-pro` → 30, `individual-pro-v1` → 80, …).
- Credit balances (monthly remaining / purchased / free), plan name and status, billing-period end, and billing-period totals. Every bar and balance is labelled in **plan credits**, the unit the API reports, never in USD.
- Command Code grants a credit pool per plan and scales it per model. On GOAT with DeepSeek V4.1 Flash the pool is 70 credits, split into a 14-credit 5-hour window, a 35-credit weekly window, and the 70-credit monthly allowance — 0.7× the advertised $20 / $50 / $100, so 35 credits/week is roughly $50 of list-price DeepSeek V4.1 Flash usage. A bar at 100% therefore means the plan's real window limit, not a smaller dollar cap. Other plans and models report their own caps; nothing is hardcoded here.
- A per-account **refresh quota** button and a **refresh all** button (which returns immediately and refreshes in the background).
- Each card has a collapsible **Boosted allowance** tracker. Command Code publishes a monthly allowance per model (the "boosted usage" deals), all charged from the same credit pool, so one model's dollars per credit differ from another's. The table shows, per boosted model, its advertised allowance, the multiplier against the plan's credit pool, and the remaining USD allowance derived from the account's remaining credits; the summary line also estimates the 5-hour and weekly windows. The catalog is vendored from [commandcode-catalog](https://github.com/peach0x33a/commandcode-catalog) (`internal/app/allowances.json`, refreshed with `go generate ./internal/app`) and embedded in the binary - no network call, no configuration. These USD figures are **estimates** labelled `est`; the credit numbers remain authoritative, and plans without a published per-model table (Provider, Ultra, Max) show no tracker.

Quota refresh runs once shortly after startup and every 5 minutes afterwards; the latest snapshot is cached in `usage.json` so it survives restarts. Disabled accounts (`enabled: false`) are skipped by the timed refresh, but their last successful snapshot is kept, and the manual refresh endpoints still apply to them. A failed query keeps the last successful snapshot and only records the error and check time. These endpoints come from [commandcode-usage](https://github.com/MAXeaglet/commandcode-usage); they are unofficial, so the parser tolerates field drift (camelCase or snake_case, epoch seconds / milliseconds / ISO timestamps, flat or `data`-wrapped responses).

### Admin API

The UI talks to a JSON API under `/admin/api/*`, authenticated with `Authorization: Bearer <admin_password>` (works for scripts and curl too):

```text
GET    /admin/api/overview
GET    /admin/api/accounts
POST   /admin/api/accounts             {"name": "...", "api_key": "..."}
PATCH  /admin/api/accounts/{id}        {"enabled": true}, {"name": "..."}, {"api_key": "..."} or {"pause_below_credits": 10}
DELETE /admin/api/accounts/{id}
POST   /admin/api/accounts/{id}/test
POST   /admin/api/accounts/{id}/quota/refresh
POST   /admin/api/quotas/refresh       202 + background refresh of every account; with {"id": "..."} it refreshes one account synchronously
GET    /admin/api/models
PUT    /admin/api/models               {"exposed": ["model-id", ...]}
POST   /admin/api/models/refresh       re-fetches the upstream model catalog via the primary account; returns {"loaded": <n>}
GET    /admin/api/keys
POST   /admin/api/keys                 {"name": "..."} — the key value is always server-generated
GET    /admin/api/keys/{id}/reveal
PATCH  /admin/api/keys/{id}            {"enabled": true} or {"name": "..."}
DELETE /admin/api/keys/{id}
GET    /admin/api/settings
PUT    /admin/api/settings
GET    /admin/api/logs?after=SEQ
GET    /admin/api/kiro                 Kiro backend status (see below)
POST   /admin/api/oauth/start
POST   /admin/api/oauth/complete   {"callback_url": "<the full link the browser lands on after the redirect>"}
GET    /admin/api/oauth/status
POST   /admin/api/oauth/cancel
```

`GET /admin/api/accounts` includes a nested `quota` object per account, a `boosted` object (`plan`, `pool_credits`, `standard_usd`, `standard_models`, `models[]` with `allowance_usd` / `factor` / `remaining_usd` / `five_hour_usd` / `weekly_usd`, plus the catalog source and capture date), and `available_models` / `available_model_count` computed from the account's plan and credits; `GET /admin/api/models` returns model capability/plan metadata (`category`, `minimum_plan`, `max_output_tokens`, `vision`, `thinking`, `zdr`, `hidden`, `in_plan_intersection`) plus top-level `plan_intersection_active` and `plan_intersection_count`; `GET /admin/api/overview` includes a `quotas` summary (`synced`, `exceeded`, `low_balance`, `last_checked_at`). `GET /admin/api/kiro` returns the Kiro backend state shown on the Overview tab:
- `state`: one of `disabled`, `unavailable` (kiro-cli not on PATH), `no_key`, `error` (the latest request failed) or `ready`.
- kiro-cli `binary`, `binary_path` and `version`.
- `api_key_configured`: whether `KIRO_API_KEY` is set. The value itself is never returned.
- `models`, `active` / `max_concurrent` processes, `requests`, `failures`, `credits`.
- `last_success_at`, `last_error` / `last_error_at`, and `home_dir`.

These counters are in memory only and reset on restart.

## HTTP API

### `GET /health`

No authentication required.

```json
{"status":"ok"}
```

### `GET /usage`

No authentication required. Returns locally accumulated usage counters plus per-account and per-client-key breakdowns:

```json
{
  "total_requests": 1,
  "prompt_tokens": 7527,
  "completion_tokens": 55,
  "cache_read_tokens": 7424,
  "cache_write_tokens": 0,
  "accounts": {
    "a1b2c3d4": {"requests": 1, "prompt_tokens": 7527, "completion_tokens": 55, "cache_read_tokens": 7424, "cache_write_tokens": 0}
  },
  "client_keys": {
    "k9f8e7d6c": {"requests": 1, "prompt_tokens": 7527, "completion_tokens": 55, "cache_read_tokens": 7424, "cache_write_tokens": 0}
  }
}
```

Usage is persisted to `usage.json`, which is ignored by git. Cached quota snapshots also live in that file but are never exposed here.

### `GET /v1/models`

Returns the non-hidden upstream model catalog after applying `exclude_models`/`expose_models` filtering and the plan/credit intersection across all enabled accounts (failing open if no enabled account has quota/plan info yet). The catalog refreshes in the background every 15 minutes using conditional ETag (`If-None-Match` / `304`) requests. Each entry carries `context_window` and capability metadata when reported by upstream. When the Kiro backend is enabled, the configured `kiro/<id>` models are appended unfiltered.

`type` and `display_name` are included for Anthropic clients.

### `POST /v1/web-search`

Requires local client Bearer auth. Bridges web search requests to Command Code's `/v1/web-search` with multi-account rotation, failover, `X-Cmd-Zdr`, and `X-Session-Id` forwarding.

Request body:

- `query` (required, non-empty string)
- `numResults` (optional integer, `1`–`10`)
- `allowedDomains`, `blockedDomains` (optional string arrays)

### `POST /v1/web-fetch`

Requires local client Bearer auth. Bridges page fetch requests to Command Code's `/v1/web-fetch` with multi-account rotation, failover, `X-Cmd-Zdr`, and `X-Session-Id` forwarding.

Request body:

- `url` (required, non-empty string)
- `format` (optional: `"markdown"`, `"text"`, or `"html"`)

### `POST /v1/chat/completions`

Accepts OpenAI-style chat completion requests and forwards them to Command Code. Requests for excluded models return `404` with an OpenAI-compatible error JSON shape.

**Model IDs** must match `/v1/models` output exactly, including the provider prefix:

```text
deepseek/deepseek-v4-flash          ✓
deepseek-v4-flash                   ✗ missing provider prefix
deepseek-ai/deepseek-v4-flash       ✗ wrong provider prefix
```

**Supported request styles:** plain text messages, multimodal content arrays, `stream: true` server-sent events, and `stream: false` JSON responses.

**Reasoning effort:** `reasoning_effort` is forwarded to Command Code as `params.reasoning_effort`. Accepted values are `off`, `low`, `medium`, `high`, `xhigh`, and `max`; `none` maps to `off` and `minimal` maps to `low`. Omitting the field leaves the upstream model/provider default in effect. Unsupported values return `400 invalid_request_error`. Each chat request logs a `[CHAT] model=... reasoning_effort=...` line; aliases show the forwarded value plus the original spelling.

**Sampling & tool choice:** `temperature` (in `[0, 2]`, including `0`) is forwarded to Command Code as `params.temperature` when provided, and omitted otherwise; out-of-range values return `400 invalid_request_error`. `tool_choice` supports `"auto"`, `"required"`, `"none"` (clears forwarded tools), and `{"type":"function","function":{"name":"..."}}` (narrows forwarded tools to the named function); unknown tools or unsupported values return `400 invalid_request_error`.

**Session affinity & prompt caching:** Each conversation derives a stable RFC 4122 UUID sent in `x-session-id`, `CommandCode-Session-Id` and `threadId` so multi-turn requests stick to the same upstream cache affinity without colliding across unrelated conversations. Precedence: `X-Session-Id` header → `prompt_cache_key` body field → deterministic hash of `(model, system, first user message)`. With multiple upstream accounts configured, a new session ID starts on the least-used account and later requests with the same session ID stay on the account that served it (see [Multi-account rotation](#multi-account-rotation)), failing over to the next healthy account on rate limits or errors.

**Images:** the gateway accepts several image shapes and converts them to Command Code image blocks:

- `{"type":"image_url","image_url":{"url":"data:image/...;base64,..."}}` — standard OpenAI
- `{"type":"image_url","image_url":"data:image/...;base64,..."}` — string form
- `{"type":"input_image","image_url":"data:image/...;base64,..."}`
- `{"type":"image","source":{"type":"base64","media_type":"...","data":"..."}}` — Anthropic style

Image data must be inline base64 (`data:image/...;base64,...`). Remote HTTP(S) image URLs and any other URL scheme are rejected with `400 invalid_request_error` — the gateway never downloads remote images.

Upstream `inputTokenDetails.cacheReadTokens` is exposed in the response as `usage.prompt_tokens_details.cached_tokens`. `cacheWriteTokens` is available in `/usage` but not in the Chat Completions response, because OpenAI's standard usage schema has no cache-write field.

### `POST /v1/messages`

Anthropic Messages API on top of the same account rotation, model filtering, ZDR and usage accounting. The client key is accepted as `x-api-key` or `Authorization: Bearer` (on every client endpoint), and errors use the Anthropic shape. To use Claude Code:

```bash
export ANTHROPIC_BASE_URL=http://localhost:11434
export ANTHROPIC_AUTH_TOKEN=<local-api-key>
export CLAUDE_CODE_ATTRIBUTION_HEADER=0   # optional: keeps its attribution line out of the prompt
claude --model claude-opus-5-5            # any ID or alias from /v1/models
```

- **Supported:** text, base64 images, plain-text documents, tools and tool results, thinking, `system` messages inside `messages`, and `ping` keep-alives while the upstream is silent.
- **Effort:** `output_config.effort` maps to `reasoning_effort`. A level the model lacks is lowered to the nearest one it has, or omitted. `thinking: {"type":"disabled"}` maps to `off` where the model supports it.
- **Thinking** is returned only when requested, with an empty `signature` because the upstream exposes none.
- **Session affinity:** `X-Session-Id`, then `X-Claude-Code-Session-Id` (plus the agent ID for subagents), then the conversation hash.
- **Rejected with `400`:** PDFs, image URLs, Anthropic server tools such as `web_search`, and `kiro/*` models.
- **Accepted but not enforced:** `cache_control`, `stop_sequences`, `top_p`, `top_k`, `output_config.format`, `tool_choice: any`, and `disable_parallel_tool_use`; the gateway has no upstream field for them.
- `/v1/messages/count_tokens` is not implemented; Claude Code falls back to its own estimate.

## Running behind nginx

If nginx and cmdcode2api run on the same host, keep forwarding Cloudflare's `CF-Connecting-IP` and `X-Forwarded-For` headers. The server accepts these headers only from loopback proxy connections, then uses the resolved address for HTTP logs and admin login rate limiting. Direct connections with forged proxy headers continue to use their TCP peer address.

For `X-Forwarded-For`, only the rightmost entry (the one an appending proxy wrote) is honored: leftmost entries are client-controlled, and a client forging a fresh one per request would rotate its rate-limit key. Do not preserve the client-supplied header via `proxy_add_x_forwarded_for`, and prefer allowing only Cloudflare's published proxy CIDRs at the nginx level so `CF-Connecting-IP` cannot be forged by connecting to the origin directly. If nginx itself also needs `$remote_addr` to represent the end user, configure `real_ip_header CF-Connecting-IP` with Cloudflare's published proxy CIDRs.

Client Bearer Tokens are any key from the `api_keys` list in `config.yaml`.

## Project layout

```text
cmd/cmdcode2api/   CLI entrypoint
internal/app/      gateway implementation
internal/web/      embedded single-file WebUI (index.html)
```

## Files intentionally not committed

The repository ignores runtime/secrets artifacts:

```text
cmdcode2api
cc-gateway
config.yaml
usage.json
*.exe
.oauth_state
.oauth_url
```

## Notes

This is a personal utility gateway and currently targets the Command Code API shape observed during development. If Command Code changes its internal API, the adapter may need updates. The project was originally named `cc-gateway` and was renamed to avoid confusion with Claude Code's common `cc` abbreviation.
