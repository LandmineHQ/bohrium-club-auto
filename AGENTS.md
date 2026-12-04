# AGENTS.md

Repository guidance for automated coding agents and human contributors working on `bohrium-club-auto`.

## 1. Project Overview

`bohrium-club-auto` is a self-hosted **Go 1.24** service (`CGO_ENABLED=0` static binary using pure-Go SQLite `modernc.org/sqlite`) providing:

- Multi-account automated & manual daily task execution for **Bohrium User Community (`https://club.bohrium.com/`)** with per-account randomized time-slot check-ins and anti-burst spacing.
- Multi-account remote server-side authentication (WeChat Official Account QR scan, OAuth, OTP, `brmToken` import, automatic per-account JWT refresh), with strict per-account persistent `storeId` isolation.
- Explicit opt-in OpenAI-compatible `/v1/*` gateway: newly logged-in accounts default to `poolEnabled = false` and never enter routing until manually dragged into the routing pool; new sessions sample healthy pooled accounts with probability proportional to effective balance (`max(0, photon + org)`), bind `session_hash -> account_id` in SQLite (`data/bohrium.db`) for a hard max of 7 days, and transparently fail over + rebind pre-first-byte on 401/402/pool-removal.
- An embedded, admin-password-protected Web Dashboard (`web/` built with React + Vite + TypeScript + Tailwind CSS + shadcn/ui into `web/dist` and embedded via `go:embed all:dist`) managing multiple accounts, drag-and-drop OpenAI routing pool orchestration, 7-day SQLite session bindings, remaining photons, expiring lots, ledger history, membership quotas, knowledge-base storage capacity, daily tasks, execution logs, schedule settings, and live frontend recon drift checks.
- A built-in frontend snapshot/diff checker (`recon pull` / `recon diff`) writing local baselines to gitignored `/recon/`.

## 2. Non-Negotiable Invariants

Follow these rules strictly on every change:

1. **Chrome Browser Outgoing Fingerprint**: All outbound HTTP traffic MUST go through `internal/chromehttp` with a realistic Desktop Chrome `User-Agent`, `Sec-CH-UA`, `Sec-CH-UA-Mobile`, `Sec-CH-UA-Platform`, and `Accept-Language`. Never leak Go's default `Go-http-client`.
2. **Do Not Call Deprecated Check-In**: Never call or re-add the deprecated legacy 200-photon check-in endpoint (`/bohrapi/v1/account/user/integral_receive`).
3. **Authentic Desktop Client Task (Task #2)**: `bohrium_science_space_client` (`体验玻尔科学空间「客户端」`) MUST execute via Bohrium Desktop Client's native SciX LLM transport (`x-scix-runtime: scix_local`, no Chrome UA / `Sec-CH-UA*`): `GET /models?tag=shrimp-brain-v2` → `POST /billing/preflight` → `POST /scix/llm/chat/completions` carrying the exact `SciMaster` system prompt + tool sections + `<environment_context>`, all 16 embedded desktop `tools` (`internal/prompts/data/desktop_tools.json`, `strict: false`), canonical per-account `x-scix-execution` (`scenario: "local_agent"`), shared W3C `traceparent`, and `stream: true`; immediately cancel the HTTP stream after acceptance (`cancelAfterMs`) and report `POST /api/v1/query-events` with `task_key: "bohrium_science_space_client"` (mirroring `scix.exe` module `76272`/`93206`).
4. **Real Web Task Flow + Immediate Termination**:
   - **Task 1 (`bohrium_science_space_web`)**: Pick a random prompt from `internal/prompts/data/science_space_prompts.json`, post to `/api/v1/chat?historyCapabilities=sessionForkHistoryV1` targeting `{"kind":"team","teamId":"AgK4D5B8Fdju"}`, report `POST /api/v1/query-events`, and immediately cancel via `POST /api/v1/chat/<workflowId>/cancel` (`{"source":"api_request"}`).
   - **Task 2 (`bohrium_science_space_client`)**: Pick a random prompt from `science_space_prompts.json`, run authentic desktop client `/billing/preflight` + streaming `/scix/llm/chat/completions` with full 16 desktop tools (`desktop_tools.json`), immediately cancel the SSE stream after acceptance, and report `POST /api/v1/query-events` (`task_key: "bohrium_science_space_client"`).
   - **Task 3 (`bohrium_literature_reading`)**: Pick a random PDF from `internal/prompts/data/papers_catalog.json` (100 curated arXiv papers, cached in `data/pdfs/`, or user PDFs in `data/custom_pdfs/`), upload through `literature-sage` (`folder/create` → `file/multipart` → `/api/upload/binary` with `X-Storage-Param` → `file/submit`), register at `scix/reader/entries`, submit a random question from `literature_reading_prompts.json` with `readerEntryId`, report `query-events`, and immediately cancel the workflow.
   - **Task 4 (`bohrium_academic_writing`)**: Pick a random prompt from `academic_writing_prompts.json`, submit chat with `Referer: https://www.bohrium.com/academic-writing`, report `query-events`, and immediately cancel the workflow.
5. **No CAPTCHA Bypass**: Password login (`platform.bohrium.com/api/account/v3/login`) is only attempted when `/api/captcha/check_user` explicitly returns `skip: true`. Never implement CAPTCHA solving or bypass logic; guide users to WeChat QR login or `brmToken` import.
6. **Admin Authentication Gate**: Keep all operational `/api/*` endpoints inside the `requireAdminMiddleware` chi route group in `internal/server/server.go`. Only `/healthz`, static SPA assets, and `/api/auth/{status,login,logout}` are publicly reachable.
7. **No Vendored Upstream Recon or Runtime Secrets**: Never commit `/recon/`, `/bohrium/`, `/data/`, tokens, passwords, or downloaded upstream bundles to Git.
8. **Pure-Go Static Builds (`CGO_ENABLED=0`)**: Only pure-Go dependencies (`modernc.org/sqlite`, `github.com/go-chi/chi/v5`, `github.com/google/uuid`) are permitted so `CGO_ENABLED=0` static cross-compilation across all 5 OS/arch targets and minimal Alpine Docker builds remain fast, reproducible, and self-contained.
9. **Explicit OpenAI Pool Opt-In & 7-Day Binding Cap**: Newly authenticated or migrated accounts MUST default to `poolEnabled = false`. SQLite `session_bindings` MUST strictly enforce a 7-day hard TTL (`created_at + 7d`, physically purged on expiry) and per-account isolated `storeId`.
10. **Run-Level Photon Accounting**: A round that issued tool calls keeps the session's single open-round marker (run, call, tool-call IDs, owner scope, start time) until a matching continuation completes and upstream accepts settlement; an unrelated request in the same session must neither clear that marker nor cancel that round. A later tool-producing round that cannot claim the occupied slot settles itself on completion. A continuation whose round is missing, whose tool-call ID does not match, or whose marker is older than 2 hours starts a new run and MUST still be forwarded instead of being rejected. Call `rounds/finish` only when the turn completes, fails, or is cancelled, and let the background sweep settle a tool batch that stayed unanswered for more than 2 hours so an abandoned round cannot remain unsettled. `failedCallId` may accompany only `status: "failed"`; upstream rejects a cancelled round that carries one with HTTP 400 `invalid billing finish`, and a 409 `finish_conflict` means the round already holds a terminal state, so both that conflict and a round `billing/sessions` already reports settled MUST release the marker instead of being retried: a marker that never clears blocks every later round in its session and turns one abandoned turn into per-request settlement. The optional first-session title call MUST complete before settlement. Count each `(api_key_id, run_id)` once, preserve settled amounts against stale pricing, distinguish unknown costs from known zero, and retain key totals when analytics logs are cleared. Scope local session and tool state by API key and account without changing upstream session IDs.

11. **Error Provenance**: Every `/v1/*` failure MUST be written through `Gateway.fail` with a `GatewayError` resolved from the `errRegistry`, so the response envelope, the `gateway_usage_logs` row, and the process log all carry the same `origin` (`client` / `club-auto` / `upstream`) and `stage`; this includes router-level 404/405 responses and recovered handler panics. Client-facing `error.message` MUST start with `[client] `, `[club-auto] `, or `[upstream] `; responses MUST expose `X-Request-Id` (equal to the stored row ID, always the terminal attempt's row) plus `X-Bohrium-Error-Origin/-Stage/-Code` whenever the status line was still fresh — a failure that follows a committed keepalive can only report its provenance in the body's `error` object, since those headers are no longer writable — and upstream request IDs travel only as `X-Upstream-Request-Id` after passing the opaque-ID filter. Never surface upstream URLs, hosts, IPs, brand names, or raw upstream text to callers — scrubbing applies even when the message is labelled `[upstream]`. Ingress rejections (API key, rate limit, quota, unknown endpoint) and superseded native-service failover attempts are recorded with `Uncounted` set so they never consume the caller's own quota; malformed-request rejections stay counted because they are real caller requests. Failed-request evidence lives in `gateway_error_events` (`gateway.errorCapture` default `full`), is bounded to one `errorCaptureMaxBytes` budget per failed request, redacts inline binaries by value shape (not only by key: `data:`, `b64_json`, `file_data`, `source.data`) and credential query parameters, is capped at 20000 rows, and is purged independently (`gateway.errorCaptureRetentionDays`, default 14). An upstream failure reported inside a 200 stream (`error` chunk, `response.failed`) MUST be recorded as a failure, never as HTTP 200. `/v1/tools/fetch` never commits a keepalive status: it emits HTTP 103 Early Hints on the keepalive schedule instead, so its error responses always arrive with a real status line and the provenance headers. Every other synchronous service endpoint still commits 200 plus whitespace.

## 3. Repository Layout

```text
cmd/bohrium-club-auto/main.go     CLI entry point (serve, recon pull, recon diff, version)
internal/chromehttp/              Chrome UA & Client Hints HTTP client wrapper + tests
internal/config/                  Atomic config.json management, env overrides, first-boot password
internal/store/                   Pure-Go SQLite (data/bohrium.db) multi-account, 7d session bindings, photon accounting, session/tool state, responses & logs store + lossless legacy state.json migration
internal/prompts/                 go:embed loader for prompt corpora & 100-paper catalog + tests
  data/science_space_prompts.json     330 scientific prompts (Task 1)
  data/academic_writing_prompts.json  320 academic writing prompts (Task 4)
  data/literature_reading_prompts.json 220 PDF reading prompts (Task 3)
  data/playground_prompts.json         100 OpenAI Gateway Playground random test prompts
  data/papers_catalog.json            100 curated open-access arXiv papers (Task 3)
  data/scimaster_system_prompt.txt    Bohrium desktop SciMaster system prompt
  data/desktop_tools.json             Exact 16 Bohrium desktop built-in OpenAI tools (Task 2)
internal/bohrium/                 Upstream Bohrium API client & multi-account Manager
  endpoints.go                        Host URLs, constants, header builders, JWT parser, AccountStore interface
  manager.go                          Multi-account Client pool manager (per-account isolation, login scopes, balance sync)
  auth_login.go / auth_session.go / auth_helpers.go  WeChat QR/OAuth/code/password/token login, token refresh, club session/enroll, AES & CAPTCHA helpers
  wechat_binding.go                   WeChat QR phone binding SMS sender & regist_and_bind client
  tasks.go                            Plaza daily task listing, claim-all/claim-one, 4-task classification
  assets.go                           Photons, wallet, expiring lots, ledger, quotas, storage capacity
  papers.go                           PDF selection, cache, arXiv download + mirror fallback, offline fallback
  desktop_task.go                     Task #2 Bohrium desktop client executor (full 16 tools + SciMaster + immediate stream cancel + query-events)
  executor.go / executor_tasks.go / executor_reader.go  4-task orchestration, PDF upload/reader polling, query-events telemetry, immediate cancel
  scix_llm.go / scix_catalog.go       Bohrium desktop SciX Sigma LLM transport, execution headers, preflight & shared model catalog cache
  scix_search.go / scix_search_parse.go  Bohrium desktop SciX search client & source parser (/scix/search/{service}{path})
  scix_billing.go / scix_title.go     Run settlement (rounds/finish), billing session polling, and first-turn session title generation
  scix_mirror.go                      Optional read-only local session/event mirror client (gateway.sessionMirror)
  scix_traces.go                      Optional OTLP span trace reporter (gateway.otlpTraces)
internal/openai/                  OpenAI-compatible /v1/* chi gateway (modular handlers for models/chat/responses/images/search/balance, protocol converters, SSE stream bridges, telemetry/TTFT, photon accounting/mirroring, OTLP traces, weighted-balance PoolRouter + tests)
internal/scheduler/               Multi-account randomized daily scheduler (scheduler.go, manual.go, jobs.go) + token refresh + balance sync + binding TTL purge
internal/recon/                   Frontend snapshot/diff engine (snapshot.go, diff.go) + contract marker scanner + tests
internal/server/                  chi-based HTTP server with grouped requireAdminMiddleware routes (server.go, spa.go, auth.go, auth_handlers.go, system_handlers.go, accounts_admin.go, gateway_admin.go, gateway_analytics.go, gateway_keys.go, wechat_binding.go + tests)
web/                              React + Vite + TypeScript + Tailwind CSS + shadcn/ui frontend (compiled into gitignored web/dist, embedded via web/embed.go)
docs/BINARY-BUILDS.md             Multi-platform static binary & Docker build/release guide
docs/RECON-SNAPSHOT.md            Recon snapshot & drift check guide
docs-site/                        VitePress documentation site (independent npm package)
.github/workflows/                CI, multi-platform binary build/release, Docker build/GHCR push, recon check, VitePress Pages deploy
```

## 4. Upstream API Contract Notes

- **Key balance display (`GET /v1/user/balance`)**: Token-limited keys always report TOKEN. Other keys default to PHOTON; `gateway.balanceCurrency: "CNY"` selects CNY for both photon-limited and unlimited keys at `gateway.photonPerCny` (default 100 photons = 1 CNY). Convert decimal amounts with exact arithmetic and round up to cents; preserve integer token balances in JSON. Photon quota fields and their `quota.unit` remain in PHOTON; token quota fields remain in TOKEN. `pool_total` always stays in PHOTON (`pool_unit: "PHOTON"`) and keeps its integer floor. These display settings are exposed in the gateway settings UI and GET `/api/gateway/status`; PUT `/api/gateway/settings` validates PHOTON/CNY and a finite positive rate, persists partial updates, and applies them immediately; accounting, admission, and routing weights remain unchanged.

- **`club.bohrium.com/api/plaza/tasks*`** requires:
  - `Cookie: brmToken=<jwt>`
  - `Origin: https://club.bohrium.com`
  - `Referer: https://club.bohrium.com/`
  - `X-Plaza-Daily-Task-Gateway: production`
  - Missing `Origin`/`Referer` triggers HTTP 403.
- **`sb-cloud.dp.tech/api/v1/chat`**:
  - Query string: `?historyCapabilities=sessionForkHistoryV1`.
  - Auth: `Authorization: Bearer <brmToken>`.
  - Do **not** send `x-shrimp-client-surface` or `Idempotency-Key` to `sb-cloud.dp.tech` (only include them when falling back to `agent.bohrium.com`).
- **Recon HTML Diff Normalization**:
  - Bohrium's CDN injects a per-request `clientSignal="..."` attribute into entry HTML. `internal/recon/snapshot.go` normalizes `clientSignal` and `nonce` before hashing HTML so `recon diff` reports genuine frontend updates only.
  - First-party `cdn.bohrium.com/platform/web/*` scripts are crawled alongside `club.bohrium.com` and `platform.bohrium.com` to verify login contract markers.
- **Desktop Login Entry (`platform.bohrium.com/login`)**: the Dashboard's official-login link is a copyable `target="_blank"` anchor (never a scripted popup) sending `business=Bohrium`, `channel=scix-desktop`, a `lang` from the platform enum (`zh-cn` / `en-us`), and `client_capabilities=edu_org_login,carsi_login`; the login card reads those query parameters into the channel's capability list and caches it per channel in session storage, and it degrades the desktop login card when `client_capabilities` is absent. Do NOT send desktop-webview-only parameters (`parent_origin`, `redirect`, `insLogoUrl`, `hide*`, `hls`, `hol`, `hel`, `hcarsi`): they target the embedded desktop webview host or a third-party CDN asset and are inert in a browser tab. Clicking the link must also switch the dialog to the token tab so the `brmToken` paste box is on screen when the operator returns.
- **Desktop First-Login Benefit (`/bohrapi/v1/sigma-search/api/v1/scix/membership/*`)**: the benefit is a one-off trial membership that upstream grants when the desktop client first activates; the client itself only reads three endpoints (`client-activity` with `?channel=scix-desktop`, `activate_application_status`, `info`) and never posts a claim. club-auto exposes `GET /api/accounts/{id}/benefits/client-login` as a read-only status view and MUST NOT call any claim endpoint: `POST /platform-gateway.dp.tech/platform-gateway/v1/membership/receive_photon` answers HTTP 200 with `code=100001` (`client photon is not claimable`), so treating a 200 as a successful grant is wrong. Eligibility comes from `client-activity` (`isWithinActivityPeriod`, `isFirstLogin`, `hasOldActivityLogin`) combined with `activate_application_status.newUserBenefitHasReceived` and `hasReceivedTrialMembership`; the legacy `newUserBenefitWithinPeriod` / `newUserBenefitFirstLogin` pair belongs to a different campaign counter and must not decide whether the benefit was already received, and `hasOldActivityLogin` only blocks eligibility rather than proving a grant. `info` returns the account's current membership: `display` is the upstream flag for whether it may be shown at all, and `level` / `expireDate` / `photonNumber` / `nextBenefitDate` are display-only.
- **Bohrium Desktop SciX LLM Gateway (`www.bohrium.com/bohrapi/v1/sigma-search/api/v1/scix/llm`)**:
  - Model catalog: `GET /models?tag=shrimp-brain-v2` with `Authorization: Bearer <brmToken>`. Admins may publish a catalog model under an alias (`gateway.modelAliases`): the alias becomes the model ID on `/v1/models`, is accepted on `/v1/chat/completions` and `/v1/responses`, and is echoed back in client-facing payloads (stream frames, non-stream bodies, stored responses) while the upstream `model` field MUST always stay the canonical ID. Resolution precedence is canonical catalog ID, then configured alias, then the catalog's display-name fallback, so a published ID never resolves to another model; an alias that collides with another model's ID or display name is rejected (409 on a concurrent claim) and cannot widen an API key's model allowlist.
  - Billing preflight: `POST /billing/preflight` with `{"model":"<id>"}`. The client admits a **user turn**, not a request: only a turn's first model call is admitted, and a request that *answers* a tool call the session's open round issued rejoins that round and is forwarded without another preflight. Merely mentioning a call in history is not an answer, so a new user turn after an abandoned tool batch is admitted again and starts its own round; admission must never be keyed on message shape alone. Preflight is skipped entirely for `/v1/images/generations`, `/v1/tools/search` and `/v1/tools/fetch`, and gateway preflight failures stay fail-closed even though the desktop client fails open.
  - Completions & Responses: `POST /chat/completions?tag=shrimp-brain-v2` and `POST /responses?tag=shrimp-brain-v2` require `Authorization: Bearer <brmToken>`, `traceparent` (`00-<32hex>-<16hex>-01`), and unpadded-base64url `x-scix-execution` JSON with `"version":1` and `"scenario":"local_agent"` plus canonical UUIDs (`storeId`, `rootSessionId`, `sessionId`, `callId`, `rootRunId`, `runId`, `purpose`, `recoveryAttempt`, `sessionCreatedAt`, `question`).
  - Upstream enforces per-model endpoint routing (`api: "chat_completions"` models reject `/responses`, omitted `api` models speak stateless `/responses` with `store: false`); `internal/openai` transparently bridges both directions while keeping upstream requests 100% native.
  - **Responses tool declarations**: the upstream accepts only `{"type":"function","function":{...}}` and rejects the whole request for anything else (`tools[N].type: unknown variant`), so every declaration is projected onto a flat function tool before forwarding (`internal/openai/tool_projection.go`). A flat `function` keeps its name; a `namespace` container flattens each function or freeform member to `<namespace>__<member>` with the container description prefixed; a freeform `custom` tool becomes a function with one required string `input` carrying its grammar in the parameter description; the hosted `web_search` / `web_search_preview` declaration becomes a `web_search` function the gateway answers itself; unsupported hosted declarations (`file_search`, `image_generation`, `computer_use_preview`, `local_shell`, `mcp`) and nested containers are left out because neither the caller nor the upstream can execute them. A projected name a top-level tool already claimed keeps the top-level tool, and `tool_choice` follows the same projection, falling back to `auto` when it names a tool nothing declares. Every call is restored to the declared shape on the way back — a namespaced call returns as its bare `name` plus `namespace`, a projected freeform call returns as a `custom_tool_call` with freeform text — in streamed frames, non-streamed bodies, aggregated snapshots, and stored responses, because Codex dispatches on the (namespace, name) pair and fails any other key.
  - **Gateway-side `web_search` loop** (`internal/openai/web_search_loop.go`, chat-completions models): the upstream accepts no hosted tool, so a turn that declares one is driven by the gateway. The first upstream stream is forwarded as it arrives, except that calls to the gateway-executed tool are withheld; when such a round carries nothing but those calls, the gateway runs the search through the same desktop transport as `POST /v1/tools/search`, appends the assistant call and its result to the payload, and issues the next call in the same admitted round, splicing that stream into the one the caller is already reading. A round that also carries a caller-owned call is never spliced: it closes with that call withheld so the caller's own tool drives the next request. The caller never sees the gateway's call, keeps its own calls and text, and gets one coherent response whose `usage` totals every round; a turn that never searches streams exactly as before. The loop is bounded by `maxInternalToolRounds`, the last call is made without the tool on offer, and a model that still asks for one has the call withheld so the turn closes. A failed or inline-reported upstream error fails the turn rather than completing it empty; a failed search is reported to the model as a tool-level error; each search is bounded by `internalToolSearchTimeout`. The responses-native upstream path does not run the loop: those models keep the hosted declaration out of the forwarded set.
  - **Session mirror tool vocabulary** (`internal/openai/tool_display.go`): the session mirror and the OTLP trace render a run in the desktop client's tool vocabulary, so recorded calls are projected in `buildLogEntry` before they leave the gateway. Only the *name* is projected, because a desktop schema and a client schema describe different contracts: a desktop catalog name (matched case-insensitively) passes through, a known alias maps onto the desktop tool of the same capability family (shell execution onto `pwsh`, image viewers onto `read_image`, patch writers onto `edit`, user prompts onto `ask_user_question`, agent orchestration onto `subagent`), and a namespace-projected `<namespace>__<member>` resolves by its member. The caller's arguments travel unchanged apart from `arguments.tool`, which names the tool that was projected away so a mirrored call stays traceable; a call no alias covers becomes one `pwsh`-named entry whose `command` renders the original call and whose `arguments` keep it, bounded by `displayToolCommandMaxRunes` / `displayToolArgumentMaxBytes`. A top-level caller tool always outranks a name derived from a container or a hosted declaration. This is a display projection only: the declaration, the wire call, the caller's echoed name, and the stored request/response keep the client's own names.
  - Streaming LLM calls MUST use `chromehttp.Client.DoStream` (`Timeout: 0`, `ResponseHeaderTimeout: 3m`) so long reasoning/generation streams are never terminated by the 45s non-streaming timeout.
  - Run settlement & optional telemetry: finish root runs via `POST /rounds/finish` and poll `GET /billing/sessions?rootRunIds=...`; optional session mirror (`gateway.sessionMirror`), first-turn title call (`gateway.sessionTitle`), and OTLP traces (`gateway.otlpTraces`) default to enabled and can be disabled individually. Session mirroring covers Chat Completions and Responses runs only: `/v1/images/generations`, `/v1/images/edits` and `/v1/tools/search` are settled but never open mirror sessions; `/v1/tools/fetch` reads public web pages directly and does not open a SciX round.
  - Synchronous image services (`POST /images/generations` and `POST /images/edits`): both use `purpose: "generate_image"` with `DoNativeStreamNoRedirect`, skip the LLM model catalog and `/billing/preflight`, and support `gpt-image-2.5-flare` / `gpt-image-2.5-sunburst` (`standard` / `fine` aliases). The upstream edit payload is the desktop client's JSON shape (`images: [{image_url: "data:image/…;base64,…"}]`, at most five references, 20 MiB each), so `/v1/images/edits` accepts the OpenAI multipart contract as well as that JSON shape and normalizes both into it. The gateway caps the whole request at 32 MiB and the prompt at 32000 characters, so five 20 MiB references are not reachable through it. `n` other than 1, `size` other than `auto`, `background` other than `auto`, `response_format` other than `b64_json`, `mask` / `markup`, remote image URLs, and streaming are rejected explicitly instead of being silently dropped.
  - Desktop search proxy (`POST /scix/search/{service}{path}`): uses the 5-field `x-scix-service-execution` header without Chrome or LLM headers and routes strictly through the fixed provider allowlist (`glm`->`serper` for web, `bohrium`->`exa` for paper). Public `POST /v1/tools/search` translates DeepSeek-shaped JSON fields to this desktop search contract and requires photon-quota or unlimited keys; `POST /v1/tools/fetch` fetches only public HTTP(S) pages and uses the same key quota-unit policy. Both return stable JSON shapes and skip LLM preflight.
  - Every synchronous service endpoint (`/v1/images/generations`, `/v1/images/edits`, `/v1/tools/search`, `/v1/tools/fetch`) MUST use the same pre-header keepalive as Chat/Responses, in BOTH silent phases: waiting for upstream response headers, and waiting for the response body after a 2xx. Without it the caller's HTTP client or an intermediary aborts a connection that has said nothing. Commit HTTP 200 plus one whitespace byte once a phase exceeds the keepalive delay, keep emitting whitespace, and finish with exactly one JSON document. A rejection inside the delay keeps its classified status and its pre-first-byte failover (401 / `insufficient_balance` only); one that arrives after it travels in the response body under HTTP 200, because the status line is already on the wire, and such a response can no longer carry `X-Bohrium-Error-*`, `X-Upstream-Request-Id`, `X-Service-Call-Id`, or `Retry-After`. Account health is retired (expired / insufficient) before the commit check, so a late 401/402 still leaves the pool; only the transparent retry is refused. The keepalive removes idle time, never total latency: a caller-side total deadline is unaffected. A failure log line records `keepalive=committed` when bytes had already been sent, which is what distinguishes an aborted silent connection from an expired caller deadline.
- `/v1/tools/fetch` is the documented exception to the committed-200 rule: it sends HTTP 103 Early Hints on the same schedule, because a fetch failure must reach schema-strict tool callers as a real status — a DNS, connect, TLS, or timeout fault delivered inside a 200 body is decoded as a page and reported as a client-side parse error instead of the actual fault. Its 1xx path must not call `Flush()` on the `ResponseWriter`, because `FlushError` commits `StatusOK` when no final status is on the wire yet; `net/http` already flushes informational responses itself.

## 5. Build, Test, and Verification

Run all checks from the repository root before committing changes:

```bash
# Frontend build (writes web/dist for go:embed; web/dist/.gitkeep keeps fresh Go builds/tests working without Node)
npm ci --prefix web
npm run build --prefix web

# Static analysis
go vet ./...

# Unit and integration tests (use -race on platforms with CGO/race detector support)
go test -v ./...

# Static single-binary build
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.Version=dev" -o dist/bohrium-club-auto ./cmd/bohrium-club-auto

# Recon snapshot & drift verification (writes only to gitignored /recon/)
./dist/bohrium-club-auto recon pull
./dist/bohrium-club-auto recon diff

# Container build & local compose
docker build -t bohrium-club-auto:local .
docker compose up -d --build
```

## 6. Repository Maintenance Gotchas

- **Keep root-anchored ignore patterns**: In both `.gitignore` and `.dockerignore`, `/data/`, `/recon/`, `/bohrium/`, `/dist/`, and `/bin/` MUST retain their leading slash so `internal/prompts/data/`, `internal/bohrium/`, and `internal/recon/` stay tracked in Git and included in Docker build contexts.
- **GitHub Actions macOS runners**: Keep `macos-15-intel` and `macos-15` in `build-binaries.yml` for native smoke testing (`macos-13` and `macos-14` are retired), while `publish-binaries.yml` cross-compiles all 5 pure-Go `CGO_ENABLED=0` targets on `ubuntu-latest` to avoid hosted macOS arm64 runner capacity timeouts.
- **Timezone data**: `cmd/bohrium-club-auto/main.go` imports `_ "time/tzdata"` so `Asia/Shanghai` works reliably across minimal containers and Windows without host tzdata.
- **UI Safety**: React JSX automatically escapes rendered values; never use `dangerouslySetInnerHTML` with upstream strings in `web/src/`.
- **Documentation Sync**: Whenever environment variables, API endpoints, workflows, or recon markers change, update `README.md`, `config/config.example.json`, `docs-site/`, `docs/RECON-SNAPSHOT.md` (only for actual recon CLI/marker changes), and `AGENTS.md` in the same commit, following Section 7.

## 7. Documentation Structure, Style & Desensitization Guidelines

Use this section as the single rubric when authoring or reviewing documentation and code comments so reviews do not require re-reading every doc file.

### Document Layering & Ownership

- **`README.md`** (public GitHub landing page; highest desensitization bar):
  - Keep concise in Simplified Chinese: Docker Compose & binary quickstart, first-boot initialization, high-level feature bullets, Mermaid architecture diagram + directory tree, core environment variable table, compact `/api/*` and `/v1/*` endpoint summary tables, and local build commands.
  - Keep wording strictly neutral and generic (`bohrium-club-auto`, project-owned env/route/DB identifiers only). Do **not** use upstream Chinese brand names (e.g., `玻尔`), enumerate upstream internal hosts/contracts, or link to internal recon/protocol audit notes.
- **`docs/`** (operational maintainer guides only):
  - Restricted to `docs/BINARY-BUILDS.md` (multi-platform build & release pipeline) and `docs/RECON-SNAPSHOT.md` (operational guide for `recon pull` / `recon diff`, exit codes, `manifest.json` markers, and Dashboard usage).
  - Do **not** add ad-hoc protocol audit/research reports under `docs/`, and do **not** append dated reverse-engineering findings or live-test logs to `docs/RECON-SNAPSHOT.md`.
- **`docs-site/`** (VitePress full user & API manual; `lang: zh-CN`, `noindex, nofollow` + `robots.txt` preserved):
  - `index.md`: hero + 4 concise feature cards.
  - `guide/` (`introduction.md`, `quickstart.md`, `installation.md`, `remote-login.md`, `daily-tasks.md`, `admin-console.md`, `faq.md`): user workflows, login modes, daily tasks, console tabs, and troubleshooting using VitePress `::: tip` / `::: warning` callouts.
  - `api/` (`overview.md`, `admin.md`, `openai.md`): full endpoint tables (`<span class="api-method ...">`), parameter specs, runnable `curl`/JSON/SDK examples, and auth/quota/billing semantics.
  - `reference/` (`architecture.md`, `configuration.md`, `recon.md`, `binary-builds.md`, `docs-site.md`): module hierarchy, upstream domain contract summary table, env vars + config example, recon, and build references.
- **`config/config.example.json`**: valid JSON mirroring all user-configurable keys with safe placeholder values (`change-me-strong-password`, `sk-brm-replace-with-random-key`, `2026-01-01T00:00:00Z`).
- **`AGENTS.md`**: concise English contributor & agent guide holding durable architectural invariants, repository layout, wire-level upstream contract notes, verification commands, and review rules.

### Writing Style & Formatting Conventions

- User-facing docs (`README.md`, `docs/`, `docs-site/`) use concise Simplified Chinese, product-oriented reference prose (tables, bullet lists, runnable `curl`/JSON snippets), and spaced Arabic numerals for durations and counts (e.g., `10 分钟`, `6 位`, `7 天`, `180 秒`).
- Code comments and `AGENTS.md` use concise English describing behavior and invariants rather than discovery provenance.
- Never include AI session meta-narratives, review diaries, before/after bugfix postmortems, or experiment chronicles in tracked docs or code comments.

### Sensitive Information & Desensitization Rules

Strictly forbid committing any of the following in tracked files or Git history:

- **Reverse-engineering forensics**: exact Webpack/Vite chunk filenames, hashes, or CDN bundle URLs (`*.chunk.js`, `main.<hash>.js`), module numbers, minified symbol names, desktop installer build hashes/versions tied to local unpacks, internal bundle file paths/line numbers, and binary byte offsets.
- **Gitignored local evidence citations**: references to local paths under `/recon/` or `/bohrium/` as verification evidence in tracked docs or code comments.
- **Live-test traces & personal/environment metadata**: real test dates, timestamps, or timezones (e.g., `America/New_York`), single-run billing amounts or exact decimal charges, output byte sizes/hashes, or real account identifiers (`brmToken`, `openId`, `unionId`, phone numbers, UIDs, API keys). Always use synthetic fixtures and placeholders (`sk-brm-YOUR_KEY`, `138...`, `fixture-*`).
- **Placement rule for necessary technical details**: wire-level protocol headers/endpoints needed by users belong in `docs-site/api/` or `docs-site/reference/architecture.md`; maintainer-only protocol invariants belong in `AGENTS.md` Section 4; never leak either into `README.md` or `docs/RECON-SNAPSHOT.md`.

### Pre-Merge Review & Git Hygiene Checklist

- Keep `main` strictly linear (rebase/squash + `git merge --ff-only`; no merge commits).
- Before fast-forwarding `main`, clean and amend/squash any branch commits that previously contained un-desensitized docs or forensic comments, then audit `git log <base>..HEAD -p` and `git grep` to confirm zero forbidden artifacts exist in either the tree or commit history.
- Whenever `docs-site/` is updated, verify `npm run build --prefix docs-site` passes alongside `npm run build --prefix web`, `go vet ./...`, and `go test ./...`.
