# Kiến trúc `cmdcode2api`

Tài liệu kiến trúc nội bộ cho lập trình viên và AI agent. Hướng dẫn sử dụng và
cấu hình nằm ở [`README.md`](../README.md); quy ước code ở
[`AGENTS.md`](../AGENTS.md).

## 1. Tổng quan

`cmdcode2api` là một gateway **tương thích OpenAI** đặt trước dịch vụ
[Command Code](https://commandcode.ai/). Client dùng chuẩn OpenAI gọi gateway;
gateway dịch request sang định dạng Command Code, chuyển tiếp tới
`/alpha/generate`, rồi dịch SSE trả về thành phản hồi OpenAI.

```
┌────────────┐   OpenAI format    ┌──────────────┐   CC format     ┌────────────────┐
│  Client    │ ─────────────────► │  cmdcode2api │ ──────────────► │  Command Code  │
│ (OpenAI    │   /v1/chat/...     │   gateway    │  /alpha/generate│  upstream API  │
│  SDK/curl) │ ◄───────────────── │              │ ◄────────────── │                │
└────────────┘   chunk/JSON       └──────────────┘   SSE events    └────────────────┘
                                        │
                                        ├── WebUI /webui (admin)
                                        ├── Quota loop → /alpha/{whoami,billing,usage}
                                        └── Persistence: config.yaml, usage.json
```

Đặc điểm thiết kế:
- Binary Go đơn, phụ thuộc runtime duy nhất `gopkg.in/yaml.v3`.
- Trạng thái runtime trong bộ nhớ; chỉ `config.yaml` và `usage.json` được lưu
  xuống đĩa.
- "Personal utility gateway" — bám theo shape API Command Code quan sát được.

> **Thuật ngữ:** "cc" trong code = **Command Code**, không phải Claude Code.

## 2. Khởi động (`app.go` → `Run()`)

```
main.go → app.Run()
  ├─ parse flags: --oauth --oauth-callback --host --port --debug --version
  ├─ findConfig() → "config.yaml"
  ├─ nếu --oauth:  loadConfig → runOAuth → pool.Add(account) → saveConfig → thoát
  └─ chế độ thường:
       ├─ loadConfig()
       │    └─ nil (lần đầu) → defaultConfig() → writeConfigTemplate() → in 1 lần → thoát
       ├─ sinh admin_password nếu rỗng
       ├─ áp default: port 11434, host localhost, base_url https://api.commandcode.ai
       ├─ flag --host/--port/--debug override
       ├─ log → io.MultiWriter(stderr, ring)         # ring buffer cho WebUI
       ├─ NewAccountPool / NewCCClientWithPool / loadUsage()
       ├─ FetchProviderModels() nếu có account enabled
       └─ runServer(cc, cfg, usage, ring)
```

Các mặc định quan trọng: `Version = "v0.2.0"` (`app.go`), port `11434`, host
`localhost`, base URL `https://api.commandcode.ai`.

## 3. HTTP server & middleware (`server.go`)

`runServer()` dựng `http.ServeMux` và bọc chuỗi middleware (áp từ ngoài vào):

```
corsMiddleware → loggingMiddleware → securityHeaders → authMiddleware → mux
```

- **corsMiddleware** — `Access-Control-Allow-*`, trả 204 cho preflight OPTIONS.
- **loggingMiddleware** — log mỗi request (trừ `/health`) kèm IP đã resolve.
- **securityHeaders** — CSP, `X-Frame-Options: DENY`, `nosniff`,
  `Referrer-Policy: no-referrer`.
- **authMiddleware** — bỏ qua public path (`isPublicPath`: `/health`, `/usage`,
  `/webui*`, `/admin/*`, OPTIONS). Path khác cần `Authorization: Bearer <key>` hoặc `x-api-key`;
  tra `ClientKeyPool.Lookup`, kiểm tra enabled, nhét client-key ID vào context.

Admin có lớp auth riêng (`adminAuth`) dùng `admin_password`, rate-limit theo IP.

Server timeouts: Read 30s, **Write 600s** (cho streaming), Idle 120s. Riêng
request Kiro tự đặt write deadline = giới hạn Kiro (`kiro.timeout_seconds` /
`KIRO_TIMEOUT_SECONDS`, mặc định 30 phút) + 5 phút qua `http.ResponseController`,
để quá giờ thì trả lỗi `kiro_timeout` (`KiroProvider.timeoutError`) thay vì bị
server cắt kết nối im lặng. Graceful
shutdown qua SIGINT/SIGTERM (timeout 15s). Vòng lặp quota chạy nền, dừng theo
context khi shutdown. Catalog model cũng được làm mới nền mỗi 15 phút
(`startCatalogRefreshLoop` trong `app.go`, dùng tài khoản bật đầu tiên, gửi
`If-None-Match` nên upstream có thể trả 304); mỗi lần làm mới đọc `base_url`
trực tiếp từ `Config` nên thay đổi `base_url` lúc chạy được áp dụng mà không cần
khởi động lại. Nút "Refresh models" trên WebUI gọi
`POST /admin/api/models/refresh` (`RefreshModels`) để fetch ngay theo yêu cầu.

### Bảng route

| Method | Path | Auth | Handler |
|--------|------|------|---------|
| GET | `/health` | không | inline `{"status":"ok"}` |
| GET | `/usage` | không | `usage.Snapshot()` |
| GET | `/v1/models` | Bearer client key | `handleModels` |
| POST | `/v1/chat/completions` | Bearer client key | `kiroDispatch` → `handleKiroChat` (model `kiro/*`) hoặc `handleChatCompletions` |
| POST | `/v1/messages` | client key (`x-api-key` hoặc Bearer) | `handleAnthropicMessages` |
| * | `/webui`, `/webui/` | không (public) | `web.Handler()` (nếu bật WebUI) |
| * | `/admin/*` | admin_password | `adminMux` qua `adminAuth` |
| POST | `/admin/api/oauth/callback` | state token | `handleWebOAuthCallback` (ngoài adminAuth) |

Admin API (`admin.go` `registerAdminRoutes`): overview; accounts CRUD + test +
quota refresh; models get/put/refresh; keys CRUD + reveal; settings get/put; logs; oauth
start/status/complete/cancel. Chi tiết payload xem README mục Admin API.

## 4. Luồng một request chat (`handler.go` + `cc.go`)

```
handleChatCompletions
  ├─ MaxBytesReader 50MB → decode ChatRequest
  ├─ validate: model != "" , không bị exclude (404 nếu exclude), messages != []
  ├─ cc.Send(ctx, req)
  │    ├─ openAIToCC(req)                      # chuyển định dạng (mục 5)
  │    ├─ nếu EnabledCount()==0 → 503 no_accounts
  │    ├─ candidates = pool.AcquireOrder(sessionID, accountLoad)
  │    │     # hội thoại đã gắn → account cũ trước; hội thoại mới → account
  │    │     # dùng ít quota nhất trước; bỏ disabled/cooldown
  │    └─ lặp qua candidates:
  │         ├─ acct = candidates[i]
  │         ├─ doSend() POST /alpha/generate   # header CLI
  │         ├─ ok   → acct.RecordSuccess(); pool.Bind(sessionID, acct); return
  │         └─ lỗi  → acct.RecordFailure(err)
  │                   shouldFailover? → thử account kế / return
  │         (hết account cooldown → 429 kèm EarliestRateLimitWait)
  └─ theo req.Stream:
       ├─ true  → handleStreamWithOptions   # SSE CC → chunk OpenAI, [DONE]
       └─ false → handleNonStream           # gom SSE → 1 ChatResponse
     → usage.Record(...) qua RecorderFor(acct, clientKeyID)
     → usage.save()
```

**Bất biến quan trọng:** failover chỉ xảy ra **trước khi ghi byte đầu tiên** cho
client. Khi stream đã bắt đầu, không bao giờ replay sang account khác.

**`/v1/messages`** đi cùng luồng: `anthropicToChat` đổi request sang
`ChatRequest` rồi gọi `cc.Send`; `consumeAnthropic` đưa event từ
`ccEventNormalizer` vào `anthropicStreamWriter` (stream, có ping giữ kết nối)
hoặc `anthropicCollector` (non-stream). Model Kiro chưa hỗ trợ ở endpoint này.

`shouldFailover`:
- Thử account khác: 401, 403, 429, 5xx, lỗi transport.
- Không thử: 400/422 (bad request), `context.Canceled`,
  `context.DeadlineExceeded`, `invalidRequestError`.

429 đẩy account vào cooldown theo `Retry-After` (mặc định 60s,
`defaultRateLimitCooldown`).

## 5. Chuyển đổi định dạng (`cc.go`, `types.go`)

`openAIToCC(req)` dựng `CCRequest`:
- `resolveModelName`: giữ nguyên nếu có prefix `provider/`; nếu không, tra
  `modelCatalog`; cuối cùng suy prefix theo tên (`gemini-`→`google/`,
  `claude-`→`anthropic/`, `gpt-`→`openai/`).
- `messagesToCC`, `toolsToCC`, `extractSystem` chuyển messages/tools/system.
- Image: nhiều shape (OpenAI `image_url` object/string, `input_image`, Anthropic
  `image` block) → image block CC; chỉ nhận base64 inline, URL remote bị từ chối
  `400`.
- `MaxTokens` = `OutputTokenBudget()` (ưu tiên `max_completion_tokens`, rồi
  `max_tokens`); mặc định `defaultCCMaxTokens = 64_000`, trần
  `maximumCCMaxTokens = 200_000`.
- `Stream: true` luôn (Command Code chỉ hỗ trợ stream).

Chiều ngược lại: SSE của CC được đọc dòng-từng-dòng bằng `readSSELine` (không
dùng `bufio.Scanner` vì event tool-call có thể rất lớn — trần `maxSSELineBytes =
32MB`), decode thành `CCStreamEvent`, rồi `CCEventNormalizer` (`events.go`)
chuẩn hóa thành bốn loại: text, reasoning, tool-call, finish. Handler phát lại
dưới dạng chunk OpenAI (stream) hoặc gom thành `ChatResponse` (non-stream).

`setCCHeaders` gắn danh tính CLI trên mọi request upstream (generate + quota):
`Authorization: Bearer`, `x-command-code-version` (`ccCLIVersion = "1.96.2"`),
`x-cli-environment = "production"`, `User-Agent = "cli"`.

## 6. Account pool & client keys (`accounts.go`, `clientkeys.go`)

`AccountPool` giữ các `Account` (credential upstream Command Code):
- `AcquireOrder(sessionID, load)` trả thứ tự account cho một request, bỏ account
  disabled, cooldown, paused hoặc lỗi auth. Hội thoại đã có pin (`Bind` sau mỗi
  request thành công, TTL 6 giờ, chỉ trong bộ nhớ) đi về account cũ trước để giữ
  prompt cache. Hội thoại mới đi về account có `QuotaSnapshot.Load()` thấp nhất
  (cửa sổ 5h/ngày/tuần hoặc ngân sách tháng đầy nhất); các account chênh dưới
  10 điểm % xoay vòng round-robin. Trước đây account được chọn bằng hash của
  session ID, nên một hội thoại dài dồn hết quota vào một account.
- `Acquire()` xoay vòng round-robin thuần, chỉ còn dùng trong test.
- Mỗi `Account` có trạng thái runtime: `Errors` (atomic), `lastError`,
  `rateLimitedUntil`, `authFailures` (ngưỡng `authErrorThreshold = 3` để đánh dấu
  nghi ngờ nhưng vẫn giữ enabled).
- **ID = `"a" + hex(SHA256(apiKey)[:4])`** → ổn định qua đổi tên, không lộ key
  thô. Đổi key = đổi ID → phải `UsageTracker.MoveAccount` để giữ bộ đếm.
- `Views()` cho admin API (không bao giờ chứa key thô; chỉ `MaskedKey`).

`ClientKeyPool` tương tự nhưng cho bearer key cục bộ của client (prefix `ccgw-`,
luôn do server sinh, có mask/reveal). Dùng để xác thực request vào gateway và
tính usage theo từng key.

## 7. Quota service (`quota.go`)

`QuotaService` đọc hạn mức từ các endpoint **không chính thức** `/alpha/*`:
`whoami` (org id) → `billing/credits` (số dư + cửa sổ 5h/tuần) →
`billing/subscriptions` (gói + chu kỳ) → `usage/summary` (tổng hợp chu kỳ).

- Chạy một lần ngay sau khởi động, rồi **mỗi 5 phút** (`quotaRefreshInterval`),
  tối đa `quotaRefreshWorkers = 4` request đồng thời.
- Parser **tolerant**: camelCase/snake_case, epoch giây/mili/ISO, phản hồi phẳng
  hoặc bọc trong `data` (do endpoint không chính thức, field hay thay đổi).
- Monthly cap là **ước lượng** từ `knownPlans` (vd `individual-pro`→30); gói lạ
  → chỉ hiển thị số dư.
- Lỗi một phần ghi vào `Failures`; nếu query trả rỗng, giữ snapshot cũ và chỉ cập
  nhật `LastError`/`LastChecked`.
- Snapshot cache trong `usage.json` (sống qua restart), KHÔNG lộ ở `/usage`.

## 8. Usage tracking (`usage.go`)

`UsageTracker` đếm bằng atomic ở ba cấp: toàn cục, theo account (`accounts[id]`),
theo client key (`client_keys[id]`). Mỗi chat ghi `prompt/completion/cache_read/
cache_write` tokens. Persist `usage.json` ghi atomic (`.tmp` + rename). Cung cấp
`MoveAccount`/`DropAccount` khi key account đổi. Map
`inputTokenDetails.cacheReadTokens` của CC → `prompt_tokens_details.cached_tokens`
trong phản hồi OpenAI.

## 9. OAuth (`oauth.go`)

Hai đường cùng dùng `OAuthFlow`:
- **CLI** (`--oauth`): bind listener `127.0.0.1:5959-5968`, in URL, `Wait()`.
- **WebUI**: chế độ `NoLocalListener`; trang Command Code POST credential về
  `/admin/api/oauth/callback`, hoặc người dùng dán link redirect
  (`ParseCallbackURL`).

Bảo vệ bằng **state token** (CSRF) sinh ngẫu nhiên, dùng một lần, phải khớp flow
đang chờ. Gateway **không bao giờ fetch** link người dùng dán — chỉ parse query
cục bộ. Mỗi flow thành công **append** một account; key trùng là no-op.

## 10. WebUI & i18n

- `internal/web/web.go` nhúng `index.html` qua `go:embed`, phục vụ ở `/webui`.
  Là một file HTML single-file; cũng có thể mở trực tiếp và trỏ vào instance bất
  kỳ.
- `internal/i18n/i18n.go` dịch message admin theo `Accept-Language`
  (`i18n.FromRequest`). **EN là nguồn và fallback**; chỉ bản copy trả về admin
  được localize, snapshot lưu trữ giữ nguyên tiếng Anh.

## 11. Cấu hình & persistence

- `config.yaml` (quyền `0600`, gitignore): `api_keys`, `admin_password`, `webui`,
  `host`, `port`, `commandcode.{base_url,accounts}`, `exclude_models`. Field
  legacy đơn (`api_key`, `commandcode.api_key`) được **migrate** sang list khi
  load và xóa khi save. Getter/setter cho các field admin sửa lúc chạy
  (`ExcludeModels`, `BaseURL`, `AdminPassword`) được bảo vệ bằng `Config.mu`.
- `usage.json` (gitignore): bộ đếm usage + snapshot quota cache.
- Dự án **không** đọc biến môi trường cho cấu hình chính — tất cả qua
  `config.yaml` + flags CLI.

## 12. Triển khai

- **Dockerfile**: build tĩnh (`CGO_ENABLED=0`), image `debian:bookworm-slim` (cần
  glibc cho `kiro-cli`; tắt bằng `--build-arg INSTALL_KIRO_CLI=false`). `config.yaml` và
  `usage.json` ở volume `/data`. `EXPOSE 11434`, `CMD ["--host","0.0.0.0"]`. Build
  đổi proxy qua `--build-arg GOPROXY=...`.
- **docker-compose.example.yml**: copy thành `docker-compose.yml`, map
  `11434:11434`, volume `./data:/data`.
- **CI** (`.github/workflows/ci.yml`): vet + test (`-race`) + build trên push
  `master`/`develop` và PR; publish Docker lên GHCR cho `master` (`latest`),
  `develop` (`:develop`) và tag `v*`.
- OAuth trong container cần host network vì listener bind `127.0.0.1` trong
  namespace container — xem README.

## 12b. Backend Kiro thử nghiệm (`kiro.go`, `kiro_handler.go`)

- Bật bằng `kiro.enabled` trong config; `NewKiroProvider` trả `nil` khi tắt, và
  `kiroDispatch` khi đó trả thẳng handler Command Code (đường CC không đổi).
- `kiroDispatch` đọc body, model có tiền tố `kiro/` thì đi `handleKiroChat`,
  ngược lại khôi phục body và chuyển cho `handleChatCompletions`.
- Provider có một `HOME` riêng dùng chung (`home_dir`, rồi `$KIRO_HOME_DIR`,
  mặc định `<tmp>/cmdcode2api-kiro-home`; image Docker đặt
  `/data/kiro-home` để runtime nằm trên volume, deploy lại không giải nén lại). Lần chạy đầu kiro-cli giải nén runtime
  ~420 MB và mất ~6s vào đó, nên không tạo HOME mới mỗi request.
  `ensureHome` ghi `.kiro/settings/cli.json` tắt auto-update (nếu không, mỗi
  lần spawn kiro-cli tải ~150 MB update rồi bỏ dở); `maybePrune` xóa
  session/log/agent `gw-*` cũ hơn 1 giờ, tối đa 10 phút một lần.
- Warm pool (`kiro_pool.go`, `prewarm`, mặc định 1): giữ sẵn session đã qua
  `initialize` → `session/new` → chuyển mode, khởi động ngay lúc gateway lên
  (`KiroProvider.Start`) và tắt khi shutdown (`Close`). `take` lấy một session,
  rồi `fill` khởi động session thay thế; mỗi session chỉ phục vụ một request rồi
  bị kill. `sweep` (mỗi phút) thay các session chết hoặc idle quá 10 phút.
  Warm-up lỗi thì back-off 30s, còn request vẫn khởi động lạnh và trả lỗi thật.
  Không có `KIRO_API_KEY` hoặc binary thì không warm. Đo thực tế: kiro-cli chỉ
  đọc file agent lúc khởi động (ghi agent sau khi spawn hoặc ghi đè đều không
  có tác dụng). Vì vậy session trong pool dùng chung agent cố định
  `cmdcode2api-pool` (không có tiền tố `gw-` để `maybePrune` không xóa). System
  prompt của client đi trong message (`kiroPoolPrompt`, khối
  `<system_instructions>`), còn model đổi bằng `set_config_option` `model` và
  phải được xác nhận, nếu không thì fail closed.
- `prewarm: 0` (đường cũ): scratch dir (`work/` làm cwd rỗng, `tmp/` làm
  `TMPDIR`) và một agent `home/.kiro/agents/gw-<hex>.json` không tool, không MCP, mang model
  (bỏ trống với `auto`) và system prompt của client; xóa khi xong. Tên riêng
  để request song song không ghi đè nhau.
- Spawn `kiro-cli acp --agent-engine v3 --auth-method cli` với `HOME` đó (bỏ
  mọi `XDG_*`, nên chỉ xác thực được bằng `KIRO_API_KEY`), chạy `initialize` →
  `session/new` → `session/set_config_option` (mode = `gw-<hex>`) →
  `session/prompt`, rồi kill process.
- **Fail closed:** nếu kết quả `set_config_option` không xác nhận đúng mode
  `gw-<hex>` thì không prompt. Agent mặc định của v3 tự chạy lệnh shell "chỉ
  đọc" (vd `whoami`) mà không xin permission.
- Credit lấy từ `session_info_update` có `_meta.kiro.kind = turn_completion`
  (không cộng `session_usage` vì đó là tổng dồn), chỉ ghi log.
- `acpConn`: goroutine đọc stdout chuyển response về call đang chờ, còn
  `session/update` đi qua channel để chỉ goroutine handler ghi `ResponseWriter`.
  `session/request_permission` luôn bị từ chối; method khác trả `-32601`.
- Header SSE chỉ gửi khi có delta đầu tiên, nên lỗi trước đó vẫn là HTTP error
  chuẩn OpenAI (cùng tinh thần bất biến "failover trước byte đầu").
- Giới hạn: chỉ text, usage token = 0 (Kiro tính credit).
- Log mỗi lượt có `kiroTiming`: `warm`, `queue` (chờ slot `max_concurrent`),
  `start`/`session` (khởi động; bằng 0 nếu dùng session có sẵn), `ttft`, `total`.
- Client tools mặc định dùng **tool calling native** (`kiro_native.go`,
  `native_tools`, `KIRO_NATIVE_TOOLS=false` để tắt):
  - `kiroNativeHub` mở listener MCP (streamable HTTP, chỉ trên `127.0.0.1`,
    cổng ngẫu nhiên). Mỗi lượt có một token trong path `/mcp/<token>`.
  - `begin` khởi động session riêng: không dùng pool, vì Kiro đọc `tools/list`
    ngay lúc `session/new`. Agent `gw-<hex>` chỉ có `tools: ["@gw"]` và nhận
    `mcpServers` qua `session/new`.
  - `drive` chạy `session/prompt` của cả lượt trong một goroutine và đẩy sự
    kiện qua kênh `events`.
  - `tools/call` từ Kiro bị giữ lại; sau `kiroNativeCallGrace` (để text gửi
    qua ACP tới trước) nó thành sự kiện `call`. `next` kết thúc response bằng
    `tool_calls`, rồi `park` lưu lượt theo `tool_call_id`.
  - Request sau có message `tool` cuối khớp id → `resume` đưa kết quả vào MCP,
    Kiro chạy tiếp trong cùng session.
  - Hết hạn sau 10 phút, tối đa 16 lượt đang chờ (bỏ lượt cũ nhất). Client
    ngắt kết nối hoặc gateway shutdown thì kill process.
  - Permission: Kiro hỏi consent cho từng tool MCP (`allowedTools` không đủ để
    bỏ qua). `acpConn.allowGatewayTools` chỉ bật cho session native, và chỉ
    duyệt `allow_once` khi title là `@gw/...` và `serverName` là `gw`. Mọi
    permission khác vẫn bị từ chối.
  - File agent của lượt native chỉ bị xóa khi lượt kết thúc
    (`kiroNativeHub.end`), không xóa ngay sau `session/new`. Đo trên kiro-cli
    3.11: MCP `gw` kết nối bất đồng bộ sau `session/new`, lúc đó kiro-cli đọc
    lại agent; file đã mất thì session âm thầm rơi về agent mặc định `vibe`
    (có shell, đọc file...) dù `set_config_option` đã báo đổi mode thành công.
- `trust_all_tools` (`KIRO_TRUST_ALL_TOOLS=true`, mặc định tắt) đảo ngược cơ
  chế khóa trên, tương đương `kiro-cli --trust-all-tools`. `writeAgent` ghi
  agent với `tools`/`allowedTools` = `["*"]` (gồm tool có sẵn như shell, file,
  web fetch, và cả MCP `@gw`). `acpConn.trustAll` duyệt mọi permission
  (ưu tiên `allow_once`, nếu không có thì `allow_always`). Agent pool dùng
  prompt `kiroPoolTrustedSystemPrompt`, không có câu "không có tool". Đo thực
  tế với kiro-cli 3.11: có `allowedTools: ["*"]` thì Kiro chạy shell và fetch
  không hỏi permission. Tool chạy trên máy chủ gateway, cwd là scratch dir của
  request. Tool call có sẵn không trả về client (`parseKiroUpdate` bỏ qua).
  - Request có `tools` của client (chế độ native) thì tool client được ưu
    tiên: `writeKiroAgent` chỉ cấp `@gw`, `acpConn.trustAll` tắt cho session
    đó. Lý do: tool có sẵn chạy trên máy gateway, nên model dễ tìm file của
    client ở nhầm máy. Chế độ text emulation (`native_tools: false`) dùng
    agent pool chung nên vẫn có tool có sẵn.
  - Đo trên kiro-cli 3.11: tool gọi song song được thực thi lần lượt (mỗi lúc
    chỉ một call chờ); tool bị giữ 150s vẫn không timeout.
  - Lịch sử tool khi phát lại được ghi dạng ghi chú
    (`kiroRenderNativeToolCalls`), không dùng khối `<tool_calls>`, để model có
    tool thật không bắt chước cú pháp text.
- Khi tắt native, client tools được giả lập (`kiro_tools.go`): `kiroResolveTools` áp
  `tool_choice` giống đường Command Code (`applyToolChoice`), rồi danh sách tool
  và format gọi được nối vào prompt của agent. `kiroToolFilter` giữ lại phần
  text có thể là đầu marker `<tool_calls>`, nên marker không bao giờ lọt ra
  stream. Khi kết thúc lượt, khối được parse thành `tool_calls` và trả
  `finish_reason: tool_calls`; nếu parse lỗi hoặc tên tool lạ thì trả lại
  nguyên văn dưới dạng content. Lịch sử tool call và kết quả `tool` được phát
  lại trong transcript theo đúng format đó.
- Trạng thái (`kiro_status.go`): `kiroStats` đếm request, lỗi, credit và
  thời điểm thành công/lỗi gần nhất (chỉ trong bộ nhớ); `Run` ghi qua `defer`,
  client hủy (`context.Canceled`) không tính là lỗi. `GET /admin/api/kiro`
  trả `KiroStatus` (state `disabled`/`unavailable`/`no_key`/`error`/`ready`),
  chỉ báo `api_key_configured` chứ không trả key; `last_error` chỉ là message
  do gateway tự viết, dịch qua i18n. WebUI hiển thị ở thẻ "Kiro" tab Tổng quan.

## 13. Chạy sau reverse proxy

Server chỉ tin `CF-Connecting-IP` / `X-Forwarded-For` từ kết nối proxy loopback;
chỉ dùng cho log HTTP và rate-limit admin login. Với `X-Forwarded-For` chỉ lấy
entry phải nhất. Kết nối trực tiếp với header giả vẫn dùng địa chỉ TCP peer. Chi
tiết cấu hình nginx/Cloudflare ở README.

## Sơ đồ phụ thuộc giữa các thành phần

```
Run (app.go)
  └─ runServer (server.go)
       ├─ CCClient (cc.go) ──► AccountPool (accounts.go)
       │     └─ openAIToCC/parseSSE (cc.go) ──► CCEventNormalizer (events.go)
       ├─ ClientKeyPool (clientkeys.go)
       ├─ UsageTracker (usage.go)
       ├─ QuotaService (quota.go) ──► CCClient, AccountPool, UsageTracker
       ├─ admin routes (admin.go) ──► tất cả + i18n
       ├─ web.Handler (internal/web)
       └─ middleware + ipRateLimiter (ratelimit.go) + logRing (logbuf.go)
```
