# legado-tts 设计方案（v0.3）

给开源阅读 App「legado」用的在线朗读 TTS 服务：Go 单二进制，底层用 `edge-tts-go` 访问微软 Edge 朗读接口，对外暴露 legado 可直接填进「朗读引擎 → 在线朗读」的 HTTP 接口。

事实来源：`wujunwei928/edge-tts-go` main `df1e152`（2026-11-04）、`LegadoTeam/legado` main（浅克隆于 2026-12-24）。文中标「实测」的结论已在开发机对真实 Edge 接口验证过。

## 1. 结论先行

1. **协议照 legado 的规矩来**：成功 = `200 + audio/* + 完整音频 + 精确 Content-Length`；失败 = 非 2xx + `text/plain; charset=utf-8` 的错误文案。legado 只看 `Content-Type`：去掉 `;` 后等于 `application/json` 或以 `text/` 开头就当错误文案（抛异常进日志），其余一律当音频流交给 ExoPlayer，且**不检查状态码**（`HttpReadAloudService.kt:806`、`OkHttpUtils.kt:29`）。所以失败响应绝不能漏写 `text/plain`，否则报错正文会被当成音频播放。另按 legado 逻辑，单条错误进日志、前 5 次以静音替代，第 6 次才弹窗暂停——这是客户端行为，服务端不为此改变响应。
2. **在 GitHub fork 上打补丁，方便向上游提 PR**：fork `github.com/everyx/edge-tts-go`，`go.mod` 的 module path 保持上游原名（PR 时零额外改动），服务通过 `go.mod replace github.com/wujunwei928/edge-tts-go => github.com/everyx/edge-tts-go v0.0.3-0.20261224092353-f697ad499e3f` 引用。基线是 main `df1e152`（tag `v0.0.2` 早于 Sec-MS-GEC v2 修复，用 tag 会 403）。
   - 分支约定：`main` 只同步上游不落补丁；补丁放独立分支（如 `feat/context-timeout`），按下面 4 项拆 4 个 commit，上游可分项合入。上游合并后删掉 `replace`、回到上游版本。
   - **API 保持向后兼容**（新增 `StreamContext(ctx)` / `ListVoicesContext(ctx, proxy)`，原 `Stream()` / `ListVoices(proxy)` 签名不动、内部转发），因此 fork 自身 `go build ./...`、`internal/cmd` 不用改，上游评审也无需接受破坏性变更。
   - 补丁四项：
     1. `StreamContext(ctx)`：ctx 到期即关连接；读写带 deadline；reader goroutine 的 `failed` 通道改带缓冲并感知 ctx，保证取消后不残留 goroutine。
     2. 握手失败不再丢弃 `*http.Response`：先 `resp.Body.Close()`，用 `Date` 头调 `HandleClientResponseError` 校时，再返回带 HTTP 状态码的导出错误类型（`HandshakeError{StatusCode}`），供服务层分类重试。
     3. `GetUnixTimestamp` 读时钟偏移时加锁（原 `clockSkewSeconds` 写有锁读无锁，`go test -race` 会报数据竞争）。
     4. `ListVoicesContext(ctx, proxy)`：resty 请求带 context。
     5. `StreamContextTo(ctx, w io.Writer)`：音频帧到达即写入 w，支持边合成边转发；`StreamContext` 改为其缓冲包装，行为不变。
     6. `Session`：可复用的 WebSocket 连接，同一条连接可顺序发起多次合成（每次新 `X-RequestId`、重发 `speech.config`），省掉每次请求的 TCP/TLS/WebSocket 握手；连接异常或 ctx 到期即关闭失效。
3. **服务端自己切段 + 拼 MP3**：原库把整段文本塞进一条 SSML 经 64KiB WS 消息发送、不分段，也不解析时间戳。服务按句切块逐段合成，MP3 帧首尾相接；`webm` 容器不能拼，多段时拒绝。切段在**原始文本**上做、转义在每段上做，避免把 `&amp;` 切断。默认整段缓冲后返回精确 `Content-Length`；带 `stream=1` 时边收 Edge 的音频帧边写出（HTTP chunked，无 `Content-Length`），首字节从「全部合成完」提前到「第一帧到达」——实测 4 段文本首字节 1.3s、总时长 6.3s。多段文本时（仅 `stream=1`）第 1 段流式输出，其余段在后台并行预合成（`CHUNK_CONCURRENCY`，默认 2），按顺序写出，消除段间空档；非流式始终逐段顺序合成。
4. **参数全量透传并补齐 legado 直填体验**：edge 原生 `voice / rate / volume / pitch / format` 全支持，另加 `speed`（legado 的 `speakSpeed` 整数，10 = 1.0x），让 legado 官方默认模板 `?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}` 直接可用，绕开 URL 模板里 `%` 编码的坑。库的 `proxy`、建连超时提升为服务端配置。**语速有效范围是 0.5x–2x**：实测上游把 `+100%/+200%/+400%` 截到同一结果（字节数相同）、`-50%/-90%/-100%` 相同；服务端显式把 rate 截到 `[-50%, +100%]`，legado 滑条 15–50 会落在 2.0x，不报错、不震荡。
5. **文本预处理**：实测原库不转义 SSML（`text` 含 `&` 时上游返回 close 1007 `Invalid char '&' ... escape it`），服务层先剥控制字符，切段后对每段把 `& < >` 转成 `&amp; &lt; &gt;`；`voice` 原库零校验且直接拼进单引号属性，服务层强制正则白名单。

## 2. legado 端怎么填

朗读引擎（「我的 → 朗读引擎 → 新建」）的 URL 模板，推荐 GET：

```
http://HOST:8080/tts?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}
```

- `{{}}` 由 legado 内嵌 JS 求值（`AnalyzeUrl.kt:223`），`speakText`/`speakSpeed` 是注入的绑定。`speakSpeed` 取值 5–50（`ttsSpeechRate` 0–45 加 5），倍率 = `speakSpeed/10`（0.5x–5x，默认 10 = 1.0x）；超出 2.0x 的部分在服务端截到 2.0x（见 §1.4）。**不要**在模板里写 `rate={{...}}%`：裸 `%` 会让 Go 的 `url.ParseQuery` 报 invalid URL escape 并整条丢掉 `rate`；要用 `rate` 就写 `rate={{...}}%25`。
- `encodeURIComponent` 输出被 legado 判为已编码、不会再套一层；未编码的 `speakText` 会被二次处理，别用。
- 音色固定就加 `&voice=zh-CN-YunxiNeural`（当前 `zh-CN` 可用：`zh-CN-XiaoxiaoNeural`、`zh-CN-XiaoyiNeural`、`zh-CN-YunjianNeural`、`zh-CN-YunxiNeural`、`zh-CN-YunxiaNeural`、`zh-CN-YunyangNeural`）；不写用服务端 `DEFAULT_VOICE`。`volume`、`pitch`、`format` 同理可加（`format=mp3-hq` 等）。
- 其他字段：`contentType` 留空或 `audio/.*`；`concurrentRate` 留 `0`；`header` 必须是 JSON 对象，鉴权时填 `{"Authorization":"Bearer <AUTH_TOKEN>"}`（`BaseSource.kt` 按 JSON map 解析，写裸文本会被丢弃）。若想立刻看到错误弹窗，可在 `loginCheckJs` 里对非 200 响应 `java.toast(result.body.string())`。
- 长文本或 nginx 默认 8KB 请求行放不下时改用 POST（legado 的 URL 选项，`body` 用 JS `JSON.stringify` 保引号和换行；求值顺序是先替换 `{{}}` 再解析选项 JSON，`AnalyzeUrl.initUrl`，所以可行）：

```
http://HOST:8080/tts,{"method":"POST","body":{"text":{{JSON.stringify(speakText)}},"speed":{{speakSpeed}}}}
```

  表单 body 不要配 `encodeURIComponent`：legado 判定「未编码」时会把 `%XX` 再编码成 `%25XX`，念出来是乱码。

## 3. 接口

### 3.1 `GET /tts`（`POST /tts` 同参：JSON 或 `application/x-www-form-urlencoded`）

| 参数 | 默认 | 说明 |
|---|---|---|
| `text` | 必填 | 去首尾空白后为空 → 400；超 `MAX_TEXT_RUNES`（默认 8000）→ 413 |
| `voice` | `DEFAULT_VOICE`，默认 `zh-CN-XiaoxiaoNeural` | 先过正则 `^[A-Za-z0-9-]{2,64}$`，不过 → 400（防 SSML 注入）；音色表可用时再查存在性，不存在 → 400 并提示查 `/voices`；音色表不可用时放行（上游对不存在音色回 close 1007，归为 400） |
| `rate` | `+0%` | `^[+-]?\d+%$`，归一化带符号后截到 `[-50%, +100%]` |
| `speed` | 无 | 整数（JSON 里 `10` / `10.0` 都接受）1–100，映射 `rate = (speed-10)*10 %` 再截到 `[-50%, +100%]`；与 `rate` 同时出现 → 400 |
| `volume` | `+0%` | `^[+-]?\d+%$`，不截断，上游自己处理 |
| `pitch` | `+0Hz` | `^[+-]?\d+(Hz|%)$`，不截断，上游自己处理 |
| `format` | `mp3` | `mp3`（48kbps）/ `mp3-hq`（96kbps）/ `webm`（24k 单声道 Opus） |
| `stream` | `0` | `1`/`true` 启用流式响应；`0`/`false` 关闭。只影响响应方式，音频内容与缓存 key 不变 |

- URL 查询串里 `+` 解码成空格：`rate=+10%` → `" 10%"`，归一化时去空格再补 `+`；`rate=30%` → `+30%`。
- 成功：`200`，`Content-Type: audio/mpeg` 或 `audio/webm`，`Content-Length` 为精确字节数（整段缓冲后返回），`Cache-Control: no-store`，`X-Cache: HIT|MISS`，`X-Rate: <生效值>`（如 `+100%`）。
- `stream=1` 成功：`200`，`Transfer-Encoding: chunked`（HTTP/1.1，无 `Content-Length`），`X-Accel-Buffering: no`（让 nginx 不缓冲），每收到一帧音频就 `Flush()`；缓存命中时仍走完整响应（带 `Content-Length`）并标 `X-Cache: HIT`。写出首字节后再出错无法改状态码，直接中断连接（`http.ErrAbortHandler`）让客户端感知流被截断。
- 失败：`Content-Type: text/plain; charset=utf-8`，一句可行动的中文（如 `音色 zh-CN-Xxx 不存在，见 /voices`），状态码按下表：

| 状态码 | 场景 |
|---|---|
| 400 | 参数语法/取值错误、音色不存在、webm 多段、`speed` 与 `rate` 同传 |
| 401 | `AUTH_TOKEN` 已配但不匹配 |
| 413 | 请求体超 128KiB 或文本超 `MAX_TEXT_RUNES` |
| 502 | 上游失败且非超时（重试耗尽、空音频/音色下线、拼接前缀异常、403 校时后仍失败） |
| 503 | 等并发位超时（`QUEUE_TIMEOUT`）或 `/voices` 无缓存且刷新失败 |
| 504 | 单段合成超时且重试耗尽 |

- 请求体用 `http.MaxBytesReader` 限 128KiB；`r.Context()` 取消时立即退出等位与处理。

### 3.2 `GET /voices`

返回扁平 DTO `[{shortName, gender, locale, friendlyName, contentCategories, personalities}]`（由库的 `Voice` 手工映射，库结构是 PascalCase 且 `ContentCategories` 嵌在 `VoiceTag` 下）；支持 `locale=zh-CN`、`q=` 过滤。

缓存策略：内存缓存 24h，single-flight + 10s 超时（`ListVoicesContext(ctx, proxy)`）。过期后先返回旧值、后台异步刷新；刷新失败继续用旧值。无缓存时 `/tts` 不等刷新、只做 voice 正则校验；`/voices` 最多等 10s，仍无则 503 text/plain。实测当前共 309 个音色，`zh-CN` 只有 6 个（见 §2），音色存在性校验必须做——已下线音色合成会返回空音频（`NoAudioReceived`）。

### 3.3 `GET /healthz`

`200` + `{"voicesCached":bool,"inflight":int,"queued":int}`。不主动拨测上游。

## 4. 合成流水线

```
请求 → 参数校验/归一化（rate 截断） → 文本清洗(剥控制字符) → 按原始文本切段
     → [磁盘缓存命中?] → 段内转义 → 从 Session 连接池借连接合成（信号量 + 重试 + 超时）
     → 非流式逐段顺序合成 → 段前缀校验（ID3 剥离/MPEG 同步）
     → 按序拼接 MP3 → 写缓存 → 200 + Content-Length

stream=1 时：
  段 1 调 edge_tts.Session.Synthesize（流式写入 w）→ 前缀校验通过即逐帧写响应并 Flush
  同时/随后：收到段 1 首字节后才启动后续段预取（有效 worker = min(CHUNK_CONCURRENCY-1, MAX_CONCURRENCY-1)），
            预取窗口 = worker 数 + 1（允许 1 个已完成段等待写出），主循环按序写出并归还令牌；MAX_CONCURRENCY=1 或 CHUNK_CONCURRENCY=1 时退化为逐段串行流式
  任一段失败取消其余在途段；未写首字节按上面的错误响应（text/plain），已写首字节则中断连接
  边写边攒整段音频，全部成功后写缓存；流式请求也可直接命中缓存（返回带 Content-Length 的完整响应）
```

### 4.1 切段

- 上限：每段原始文本 rune 数 ≤ `CHUNK_MAX_RUNES`（默认 500），且**转义后** UTF-8 字节数 ≤ `CHUNK_BYTES`（默认 4096，按 `&`→`&amp;` 等最坏膨胀计费）。远低于 WS 消息 64KiB 上限；段更短也让单段超时风险更低、流水线更早出首帧。
- 算法：在原始文本上优先于句末标点（`。！？!?…\n；`）后切；超限句子退到逗号顿号；再不行按 rune 硬切（不切坏 UTF-8）。半角 `;` 不参与切点（避免与转义实体混淆）。
- 转义在切段后逐段做（`& < >` → `&amp; &lt; &gt;`），保证实体不跨段。
- `format=webm` 且段数 > 1 → 400 `webm 不支持长文本，请用 mp3 或缩短文本`。

### 4.2 拼接

- MP3：按顺序追加各段字节。追加前检查每段：若以 `ID3` 开头则剥离 ID3v2 标签（按 synchsafe 长度），剩余须满足 `b0==0xFF && (b1&0xE0)==0xE0`（MPEG 帧同步），否则视为上游异常按 502 处理并记录样本。实测当前返回无 ID3（`ff f3` 开头）。
- 每段由独立合成得到，段边界存在编码器 delay，可能有极短接缝；`TestRealEdge` 用多段中文文本验证拼接后能被解码且时长合理。

### 4.3 上游调用、超时、并发、重试

- 每段：通过 `EdgeStreamer` 的连接池借一条 `edge_tts.Session`，在其上执行一次合成（`Synthesize(ctx, 段文本, w, SetVoice, SetRate, SetVolume, SetPitch, SetOutputFormat)`，流式与非流式共用）；`CHUNK_TIMEOUT`（默认 30s）派生 ctx，补丁版在 ctx 到期时关闭 WS 连接并回收 goroutine。流式下一段若在写出任何字节前失败仍按重试策略重试；本段已写出字节后失败不重试（避免重复音频），直接中断连接。
- 连接池：池大小 `MAX_CONCURRENCY`，空闲超过 45s 或连接存活超过 3 分钟即关闭；启动时后台预热至多 2 条连接。借出的连接若在写出任何字节前失败（多为上游已关闭空闲连接），立即丢弃并换新连接重试一次，不消耗外层重试次数；成功后归还池中。实测本地未命中请求首字节从 ~1.3s 降到 0.4–0.8s。
- 流式预取（仅 `stream=1`）：第 1 段占 1 个全局名额，预取 worker = `min(CHUNK_CONCURRENCY-1, MAX_CONCURRENCY-1)`（≤0 时退化为逐段串行流式）；第 1 段先流式输出，收到其**首字节后**才启动后续段预取（避免预取与第 1 段抢全局并发名额），预取按索引顺序投放、窗口 = worker 数 + 1（同一时刻最多提前合成 worker+1 段，避免长文本一次性把整段音频堆进内存）。非流式始终逐段顺序合成。任一段失败会取消其余在途段并优先返回真实错误；预取等并发名额超时（KindBusy）不重试、不中断流，改为在主循环同步重试该段一次；已写出首字节后失败仍中断连接。
- 并发闸门：进程级信号量 `MAX_CONCURRENCY`（默认 4），等位时 `select r.Context().Done()`，等位超时 `QUEUE_TIMEOUT`（默认 30s）→ 503。
- 错误分类（补丁版握手失败带 HTTP 状态码，校时已在补丁内完成）：
  - 参数/音色类（close 1007 `Unsupported voice`、SSML 错误）→ 不重试，400（文本已转义仍出现则是服务端问题，记日志按 502）。
  - `NoAudioReceived`（多为音色已下线或静默失败）→ 不重试，502，提示用 `/voices` 核对音色。
  - 握手 403 → 重试一次（补丁已按响应 `Date` 校时）；仍 403 返回 502，文案带「检查主机时钟（NTP）」。
  - 握手 429 / 5xx、连接/读写错误、超时 → 每段最多 3 次尝试，退避 300ms / 1s；重试耗尽后最后为超时 → 504，否则 502。
- `DIAL_TIMEOUT`（默认 20s）传给 `SetReceiveTimeout`，只管建连。

### 4.4 缓存（默认关闭）

- `CACHE_DIR` 非空启用：磁盘 LRU（`Get` 命中刷新文件 mtime，淘汰按最近访问），上限 `CACHE_MAX_MB`（默认 64）。key = SHA-256(`CACHE_SCHEMA|voice|rate|volume|pitch|format|chunkBytes|chunkMaxRunes|text`)，其中 `rate` 用截断后的生效值、`voice` 用解析默认后的生效值；`CACHE_SCHEMA` 常量在清洗/切段/拼接规则变化时加一。
- 失败不缓存；流式请求在写响应的同时把整段音频攒进内存，全部成功后 `Put`（中途失败不落盘）。legado 本地已按「文本+语速+源」缓存，服务端缓存收益在换端/清缓存重听和多设备共用。

## 5. 配置项（flag 与环境变量二选一，flag 优先）

| 项 | 默认 | 说明 |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | 监听地址 |
| `DEFAULT_VOICE` | `zh-CN-XiaoxiaoNeural` | 请求未带 voice 时使用 |
| `PROXY` | 空 | 透传给 `SetProxy` / `ListVoices` |
| `MAX_TEXT_RUNES` | 8000 | 超限 413 |
| `CHUNK_BYTES` / `CHUNK_MAX_RUNES` | 4096 / 500 | 切段上限 |
| `MAX_CONCURRENCY` | 4 | 全局上游并发 |
| `CHUNK_CONCURRENCY` | 2 | 流式预取 worker 数上限：预取 worker = `min(值-1, MAX_CONCURRENCY-1)`，1 表示关闭预取；非流式不受影响 |
| `QUEUE_TIMEOUT` / `CHUNK_TIMEOUT` / `DIAL_TIMEOUT` | 30s / 30s / 20s | 等位 / 单段合成 / 建连 |
| `VOICE_CACHE_TTL` | 24h | 音色表缓存 |
| `CACHE_DIR` / `CACHE_MAX_MB` | 空 / 64 | 空 = 不缓存 |
| `AUTH_TOKEN` | 空 | 非空时要求 `Authorization: Bearer <token>`，失败 401 text/plain |
| HTTP 服务 | — | `ReadHeaderTimeout 10s`、`ReadTimeout 15s`（覆盖慢速 body）、`IdleTimeout 60s`、请求体上限 128KiB；响应阶段用 `http.ResponseController.SetWriteDeadline(now+30s)` 兜写阻塞 |

## 6. 代码结构与依赖

- 依赖：fork 版 `edge-tts-go`（`go.mod replace` 指向 fork 补丁分支的 commit 伪版本；补丁与 PR 说明都放 fork 仓库里，本仓库不复制源码、不建 `third_party`）；其余只用标准库：`net/http`（Go 1.22 路由）、`log/slog`。不引框架。
- 结构：
  - `main.go`：配置解析、装配、启动与优雅关闭
  - `internal/tts`：清洗、切段、转义、拼接、缓存、并发/重试编排。上游调用抽象为可注入接口 `streamer interface { Stream(ctx, text string, p Params) ([]byte, error) }`，真实实现包 `edge_tts`，测试注入阻塞/超时/各类错误/带 ID3 的假实现
  - `internal/voices`：DTO 映射、缓存、single-flight、校验
  - `internal/httpapi`：`/tts`、`/voices`、`/healthz`、鉴权、错误格式化
- 测试：单测覆盖参数归一化（含 `speed`、`+`/空格、截断、`10.0`）、切段边界（实体跨边界、硬切、长句）、转义、错误响应契约（状态码 + `text/plain`）、ctx 超时后 goroutine 与许可回收、重试分类、ID3 剥离与拼接；并发测试带 `-race`；`TestRealEdge` 真实调用（`-run RealEdge` 才跑）：单段、多段拼接、长文本、错误音色。

## 7. 已知限制与非目标

- 默认非流式：整段合成完成后一次性返回精确 `Content-Length`（legado 的流式朗读开关也能用，只是首字节 = 合成完成时间）。需要低首字节延迟时请求带 `stream=1`：服务端逐帧转发 Edge 音频帧（HTTP chunked）；缓存的音频（`X-Cache: HIT`）仍是完整响应。不做字幕/时间戳（原库丢弃 word boundary）。
- 语速上限 2.0x、下限 0.5x 是上游能力（实测截断），不是服务端选择；更高倍速超出本服务范围（legado 侧可用播放器倍速等其它手段）。
- 不做多用户配额/账号；`AUTH_TOKEN` 是唯一鉴权。不换 TTS 供应商；不支持自定义 SSML（原库只暴露 prosody 四参数，全部透传）。
- 上游限流/封禁/接口变更（Sec-MS-GEC 等）不可控：服务层做重试、校时和明确报错，接口变更需同步上游到 fork（`main` 分支 rebase/merge 上游后，补丁分支再变基）。
- MP3 跨段拼接存在编码器 delay 造成的微小接缝；若未来上游加 ID3/Xing 帧，剥离逻辑只处理 ID3v2，Xing 需届时处理。
