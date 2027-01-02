# legado-tts 设计方案（v0.5）

给开源阅读 App「legado」用的在线朗读 TTS 服务：Go 服务，底层用 `edge-tts-go` 访问微软 Edge 朗读接口，并可选通过 purego 加载原生 mili-tts Rust 引擎；对外暴露 legado 可直接填进「朗读引擎 → 在线朗读」的 HTTP 接口，另附 mili 独立引擎接入（见 §8）。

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
3. **服务端自己切段 + 拼 MP3**：原库把整段文本塞进一条 SSML 经 64KiB WS 消息发送、不分段，也不解析时间戳。服务按句切块逐段合成，MP3 帧首尾相接；`webm` 容器不能拼，多段时拒绝。切段在**原始文本**上做、转义在每段上做，避免把 `&amp;` 切断。默认整段缓冲后返回精确 `Content-Length`；带 `stream=1` 时边收 Edge 的音频帧边写出（HTTP chunked，无 `Content-Length`），首字节从「全部合成完」提前到「第一帧到达」——实测 4 段文本首字节 1.3s、总时长 6.3s。多段文本时（仅 `stream=1`）第 1 段流式输出，默认串行逐段流式输出（`CHUNK_CONCURRENCY=1`、`MAX_CONCURRENCY=1`）；调高 `CHUNK_CONCURRENCY`/`MAX_CONCURRENCY` 时才启用后台并行预合成（最多提前预取 worker+1 段），按顺序写出；非流式始终逐段顺序合成。
4. **参数全量透传并补齐 legado 直填体验**：edge 原生 `voice / rate / volume / pitch / format` 全支持，另加 `speed`（legado 的 `speakSpeed` 整数，10 = 1.0x），让 legado 官方默认模板 `?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}` 直接可用，绕开 URL 模板里 `%` 编码的坑。库的 `proxy`、建连超时提升为服务端配置。**语速有效范围是 0.5x–2x**：实测上游把 `+100%/+200%/+400%` 截到同一结果（字节数相同）、`-50%/-90%/-100%` 相同；服务端显式把 rate 截到 `[-50%, +100%]`，legado 滑条 15–50 会落在 2.0x，不报错、不震荡。
5. **文本预处理**：实测原库不转义 SSML（`text` 含 `&` 时上游返回 close 1007 `Invalid char '&' ... escape it`），服务层先剥控制字符，切段后对每段把 `& < >` 转成 `&amp; &lt; &gt;`；`voice` 原库零校验且直接拼进单引号属性，服务层强制正则白名单。

## 2. legado 端怎么填

朗读引擎（「我的 → 朗读引擎 → 新建」）的 URL 模板，推荐 GET：

```
http://HOST:8080/tts?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}
```

- `{{}}` 由 legado 内嵌 JS 求值（`AnalyzeUrl.kt:223`），`speakText`/`speakSpeed` 是注入的绑定。`speakSpeed` 取值 5–50（`ttsSpeechRate` 0–45 加 5），倍率 = `speakSpeed/10`（0.5x–5x，默认 10 = 1.0x）；超出 2.0x 的部分在服务端截到 2.0x（见 §1.4）。**不要**在模板里写 `rate={{...}}%`：裸 `%` 会让 Go 的 `url.ParseQuery` 报 invalid URL escape 并整条丢掉 `rate`；要用 `rate` 就写 `rate={{...}}%25`。
- `encodeURIComponent` 输出被 legado 判为已编码、不会再套一层；未编码的 `speakText` 会被二次处理，别用。
- 音色固定就加 `&voice=edge-zh-CN-YunxiNeural`（当前 `zh-CN` 可用：`edge-zh-CN-XiaoxiaoNeural`、`edge-zh-CN-XiaoyiNeural`、`edge-zh-CN-YunjianNeural`、`edge-zh-CN-YunxiNeural`、`edge-zh-CN-YunxiaNeural`、`edge-zh-CN-YunyangNeural`）；不写用服务端 `DEFAULT_VOICE`。`volume`、`pitch`、`format` 同理可加（`format=mp3-hq` 等）。
- 其他字段：`contentType` 留空或 `audio/.*`（留空时 legado 不校验响应头；预设命令不写该选填字段）；`concurrentRate` 留 `0`；`header` 必须是 JSON 对象，鉴权时填 `{"Authorization":"Bearer <AUTH_TOKEN>"}`（`BaseSource.kt` 按 JSON map 解析，写裸文本会被丢弃）。若想立刻看到错误弹窗，可在 `loginCheckJs` 里对非 200 响应 `java.toast(result.body.string())`。
- 长文本或 nginx 默认 8KB 请求行放不下时改用 POST（legado 的 URL 选项，`body` 用 JS `JSON.stringify` 保引号和换行；求值顺序是先替换 `{{}}` 再解析选项 JSON，`AnalyzeUrl.initUrl`，所以可行）：

```
http://HOST:8080/tts,{"method":"POST","body":{"text":{{JSON.stringify(speakText)}},"speed":{{speakSpeed}}}}
```

  表单 body 不要配 `encodeURIComponent`：legado 判定「未编码」时会把 `%XX` 再编码成 `%25XX`，念出来是乱码。
- 预设命令：`legado-tts preset [--base-url URL] [--token TOKEN] [--voice VOICE] [--voices VOICES] [--output FILE|-o FILE]` 直接输出 legado `HttpTTS` 可导入的交互式预设（总是带 `loginUi`，无固定单音色模式）：利用 legado `HttpTTS` 旧版表单登录能力——`SpeakEngineDialog` 对 `hasLoginCapability()`（`loginUrl` 或 `loginUi` 非空，`SpeakEngineDialog.kt:61`）的引擎长按/点击进入 `SourceLoginActivity`，`SourceLoginDialog` 按 `RowUi.type` 渲染 `select`（`SourceLoginDialog.kt:429-497`）与 `password`（`SourceLoginDialog.kt:367-428`），保存时写入 `loginInfo`；`HttpTTS` 的 `header` 支持内联 JS（`BaseSource.getHeaderMap` 调 `evalJS`，绑定含 `source`）。输出字段只有 `name`/`url`/`header`/`loginUi`/`loginUrl`：`loginUi` 仅两项——`音色` select（`--voices`，默认 5 个 Edge/mili 音色，`--voice` 为 `default`，不在选项时补入首位，`action:"syncVoiceVar()"`）与 `Token` password（`--token`/`AUTH_TOKEN` 有值时写入 `default`，否则留空由用户在弹窗填写）；`url` 的 POST body 用 `"voice":"{{source.getLoginInfoMap().get('音色')}}"` 引用下拉值；`header` 用 `@js:` 从 `source.getLoginInfoMap().get('Token')` 动态拼 `Authorization: Bearer`（空 Token 返回 `{}`）。`loginUrl` 定义 `syncVoiceVar()`/`login()` 将当前音色写入 `source.putVariable`（`BaseSource.kt:355-369`）；因为 legado 的 TTS 文件缓存 key 含 `sourceVariable`（`HttpReadAloudService.kt:147-168, 323-326, 880`），切换音色时 select 的 `action` 与保存时 `login()` 会同步变量，避免复用旧音色缓存（legado 默认引擎用 `clearTtsCache` 解决同类问题）。无需为每个音色生成独立引擎；不写 `id`/`contentType`/`concurrentRate`/`pauseDuration` 等选填字段（legado `HttpTTS.fromJsonDoc` 仅 `name`/`url` 为必需；`contentType` 缺省即不校验响应头，MP3/WAV 由 Media3 嗅探）。单次只生成单个引擎对象（无 `id`），重复导入会新增同名引擎而非覆盖（文档提示先删旧引擎），同时避免 legado 数组导入无 `id` 时同一毫秒生成重复主键被 Room REPLACE 覆盖。`--base-url` 归一时拒绝 query/fragment/逗号/userinfo/非法端口，保留 `%2F` 等编码路径，并按大小写不敏感拒绝 `@js:`/`<js>`（含 percent-encoded 解码后形式），避免生成被 Legado `AnalyzeUrl.analyzeJs` 当作 JS 求值的规则；`-o` 用同目录 `0600` 临时文件+rename 原子替换，拒绝符号链接/目录，显式空 `--voices=`/`--output=` 与 `-o`/`--output` 同时出现报错，类 Unix 上权限 0600（Windows 仅只读位）。engine 不单独拆变量：服务端以 `voice` 前缀（`edge-*` 走 Edge、`mili-*` 走 mili）路由，下拉直接列完整规范音色 ID（`--voices` 校验 `voiceid.Parse`）可避免非法 engine/voice 组合。

## 3. 接口

### 3.1 `GET /tts`（`POST /tts` 同参：JSON 或 `application/x-www-form-urlencoded`）

| 参数 | 默认 | 说明 |
|---|---|---|
| `text` | 必填 | 去首尾空白后为空 → 400；超 `MAX_TEXT_RUNES`（默认 8000）→ 413 |
| `voice` | `DEFAULT_VOICE`，默认 `edge-zh-CN-XiaoxiaoNeural` | 必须带前缀：`edge-<Edge音色ID>` 或 `mili-<mili音色名>`（统一由 `internal/voiceid.Parse` 解析，无前缀/前缀大小写不对 → 400）；剥离前缀后的基础音色名需符合 `^[A-Za-z0-9-]{2,64}$`（防 SSML 注入）；服务端以规范前缀路由引擎并用 `BaseVoice` 调用上游；音色表可用时按规范 ID 查存在性，不存在 → 400 并提示查 `/voices`；音色表不可用时放行（上游对不存在音色回 close 1007，归为 400） |
| `rate` | `+0%` | `^[+-]?\d+%$`，归一化带符号后截到 `[-50%, +100%]` |
| `speed` | 无 | 整数（JSON 里 `10` / `10.0` 都接受）1–100，映射 `rate = (speed-10)*10 %` 再截到 `[-50%, +100%]`；与 `rate` 同时出现 → 400 |
| `volume` | `+0%` | `^[+-]?\d+%$`，不截断，上游自己处理 |
| `pitch` | `+0Hz` | `^[+-]?\d+(Hz|%)$`，不截断，上游自己处理 |
| `format` | `mp3`（Edge）/ `wav`（mili） | Edge：`mp3`（48kbps）/ `mp3-hq`（96kbps）/ `webm`（24k 单声道 Opus）；mili：`wav` 为唯一允许值，显式 mp3/webm 返回 400 |
| `stream` | `0` | `1`/`true` 启用流式响应；`0`/`false` 关闭。只影响响应方式，音频内容与缓存 key 不变 |

- URL 查询串里 `+` 解码成空格：`rate=+10%` → `" 10%"`，归一化时去空格再补 `+`；`rate=30%` → `+30%`。
- 成功：`200`，Edge 为 `audio/mpeg` / `audio/webm`，mili 为 `audio/wav`；`Content-Length` 为精确字节数（整段缓冲后返回；mili 即使 `stream=1` 也走整段缓冲 WAV），`Cache-Control: no-store`，`X-Cache: HIT|MISS`，`X-Rate: <生效值>`（如 `+100%`）。
- Edge `stream=1` 成功：`200`，`Transfer-Encoding: chunked`（HTTP/1.1，无 `Content-Length`），`X-Accel-Buffering: no`（让 nginx 不缓冲），每收到一帧音频就 `Flush()`；缓存命中时仍走完整响应（带 `Content-Length`）并标 `X-Cache: HIT`。写出首字节后再出错无法改状态码，直接中断连接（`http.ErrAbortHandler`）让客户端感知流被截断。mili 的 `stream=1` 不 chunked，仍返回带精确 `Content-Length` 的完整 WAV。
- 失败：`Content-Type: text/plain; charset=utf-8`，一句可行动的中文（如 `音色 edge-zh-CN-Xxx 不存在，见 /voices`），状态码按下表：

| 状态码 | 场景 |
|---|---|
| 400 | 参数语法/取值错误、音色不存在、webm 多段、`speed` 与 `rate` 同传 |
| 401 | `AUTH_TOKEN` 已配但不匹配 |
| 413 | 请求体超 128KiB 或文本超 `MAX_TEXT_RUNES` |
| 502 | 上游失败且非超时（请求重试预算内仍失败、空音频/音色下线、拼接前缀异常、403 校时后最多重试 1 次仍失败、429 退避后仍失败） |
| 503 | 等并发位超时（`QUEUE_TIMEOUT`）或预算内等位耗尽（`KindBusy`）或 `/voices` 无缓存且刷新失败 |
| 504 | 单段合成超时且重试后仍超时，或重试预算耗尽且无更具体的上游错误 |

- 请求体用 `http.MaxBytesReader` 限 128KiB；`r.Context()` 取消时立即退出等位与处理。

### 3.2 `GET /voices`

返回扁平 DTO `[{shortName, gender, locale, friendlyName, contentCategories, personalities}]`（由库的 `Voice` 手工映射，库结构是 PascalCase 且 `ContentCategories` 嵌在 `VoiceTag` 下）；支持 `locale=zh-CN`、`q=` 过滤。

`/voices` 返回的 `shortName` 统一带引擎前缀：Edge 音色由 `NewEdgeFetcher` 包成 `edge-<原ShortName>`，mili 静态音色为 `mili-<base>`；`FriendlyName` 保留原始可读名。

缓存策略：内存缓存 24h，single-flight + 10s 超时（`ListVoicesContext(ctx, proxy)`）。过期后先返回旧值、后台异步刷新；刷新失败继续用旧值。无缓存时 `/tts` 不等刷新、只做 `voiceid.Parse` 校验；`/voices` 最多等 10s，仍无则 503 text/plain。实测当前共 309 个音色，`zh-CN` 只有 6 个（见 §2），音色存在性校验必须做——已下线音色合成会返回空音频（`NoAudioReceived`）。

### 3.3 `GET /healthz`

`200` + `{"voicesCached":bool,"inflight":int,"queued":int,"flights":int,"waiters":int,"mili":{"enabled":bool,"ready":bool,"inflight":int,"queued":int,"flights":int,"waiters":int}}`。顶层统计 Edge synthesizer；`flights`/`waiters` 含义同上；`mili.ready` 只表示原生引擎已加载（非主动探活）。不主动拨测上游。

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
- 流式预取（仅 `stream=1`）：第 1 段占 1 个全局名额，预取 worker = `min(CHUNK_CONCURRENCY-1, MAX_CONCURRENCY-1)`（≤0 时退化为逐段串行流式）；第 1 段先流式输出，收到其**首字节后**才启动后续段预取（避免预取与第 1 段抢全局并发名额），预取按索引顺序投放、窗口 = worker 数 + 1（同一时刻最多提前合成 worker+1 段，避免长文本一次性把整段音频堆进内存）。非流式始终逐段顺序合成。任一段失败会取消其余在途段并优先返回真实错误；预取等并发名额超时（`KindBusy`）立即交回（不写 shared lastErr），主循环在 chunk0 结束后用**同一 `chunkRetryState` 与同一预算**以 `retryBusy=true` 兜底，尝试次数跨两段累计不重置；已写出首字节后失败仍中断连接。
- 并发闸门：进程级信号量 `MAX_CONCURRENCY`（默认 1，即全局串行），等位时 `select r.Context().Done()`，等位超时 `QUEUE_TIMEOUT`（默认 30s）→ 503。
- 错误分类（按 `classifyEdgeError` 实际映射；补丁版握手失败带 HTTP 状态码，校时已在补丁内完成）：
  - `errors.Is(err, NoAudioReceived)`（上游静默无音频，多为音色下线）→ `KindVoiceUnavailable` 不重试，502；非法 MP3 前缀/空音频（本地校验失败）→ `KindUpstream` 在预算内重试（缓冲与流式统一在 attempt 内校验），耗尽 502。
  - 握手 `HandshakeError`：403 → `KindForbidden` 最多重试 1 次（无退避，已按响应 `Date` 校时），仍失败 502；429 → `KindRateLimited` 预算内重试（退避 `max(2s, jitteredBase)`）；其它状态 → `KindUpstream` 预算内重试，502。
  - 上游错误消息含 `Unsupported voice` → `KindBadRequest` 不重试，400（attempt 仅 Debug 不 WARN）；含 `close 1007`（其它 SSML 拒绝）→ `KindUpstream` 预算内重试，耗尽 502；连接/读写错误、5xx、超时 → `KindUpstream`/`KindTimeout` 预算内重试，耗尽按最后错误映射 502/504。
  - 403 第二把无退避（`retry_in_ms=0`），仍失败返回 502 且保留 cause/文案「检查主机时钟（NTP）」；其余可重试错误退避序列（第 1..7 次失败后）`300ms, 800ms, 1.5s, 3s, 5s, 5s, 5s` 各叠 ±20% jitter，单段最多 **8 次**尝试。
- **请求级重试预算 `RETRY_BUDGET`（默认 45s）**：每个请求/flight 共享一个 `retryBudget`，只扣失败 attempt 的实际耗时（封顶本次 allowance）和退避等待（先扣后睡）；成功合成耗时不扣。单次 attempt 额度 `allowance = min(remaining, QUEUE_TIMEOUT + CHUNK_TIMEOUT)`，`attemptCtx` 覆盖等名额+合成，合成内层仍受 `CHUNK_TIMEOUT` 限制；创建 `chunkCtx` 时比较 deadline，只有 attempt deadline **严格早于** `now+CHUNK_TIMEOUT` 才归预算所有（相等归 `CHUNK_TIMEOUT`），且只有 deadline 类错误才判为预算截断。
  - **上界口径**：顺序路径（非流式/串行流式/单段）额外失败等待 ≤ `RETRY_BUDGET`；流式并行预取不做启动预留，并发失败时账本扣减和可超过预算，门控在 `remaining<=0` 后不再启动新 attempt，每个已启动 attempt 墙钟 ≤ 其 allowance ≤ `RETRY_BUDGET`，在途上限 `P = min(CHUNK_CONCURRENCY, MAX_CONCURRENCY) + 1`，故**失败活动墙钟并集 ≤ 2 × RETRY_BUDGET**（默认 45s → 约 90s，小于 legado 300s 单次读超时；配置超过约 140s 时该 2× 保证不再小于 300s，文档提示）。预算消耗后新段首次 attempt 也会受剩余额度门控，可能截断本可成功的慢合成——这是硬上界的明确取舍。
  - **终局优先级**（父 ctx 存活前提下）：父 ctx 取消/超时覆盖一切 → `BadRequest`/`VoiceUnavailable` 立即返回 → 流式已 emit 不重试 → acquire 失败固定 `KindBusy`（最终 503 覆盖先前 Upstream）→ 合成阶段预算截断保留本段 `localErr`/共享 `lastErr`（无则 504「上游合成超时」）→ 正常失败记 local/shared（403 首次也入账）后按次数/预算/退避决定重试；门控无任何 lastErr 时返回 504「重试预算耗尽」（不经过「上游合成超时」文案归一）。
  - **错误日志（默认 Info 可见）**：每次失败 attempt 记 WARN：`req`（cache key 前 12 位）、`chunk`、`attempt`、`kind`、`msg`、`err`（底层 cause）、`elapsed_ms`、`retry_in_ms`、`runes`（全文）、`stream`、`format`、`voice`、`rate`；父 ctx 取消、`KindBadRequest`、预取 `Busy(false)` 降为 Debug；重试后成功记 INFO `chunk retry recovered`。HTTP 失败与流式 abort 记 WARN：`event`（`tts failed` 或 `stream aborted after response started`）、`stage`、`status`、`kind`、`msg`、`err`、`req`、`runes`、`stream`、`format`、`voice`、`rate`、`bytes`；首字节前 `bad_request` 不额外 WARN，abort 无条件 WARN（`status=200`）。`msg`/`err` 单行化并按 rune 截断到 ≤400（含结尾省略号），不记录请求正文/SSML。
- `DIAL_TIMEOUT`（默认 20s）传给 `SetReceiveTimeout`，只管建连；`EdgeStreamer.run` 池内换新连接重试 1 次不计入外层 8 次 attempt（每外层 attempt 最多 2 次连接交互）。

### 4.4 缓存（默认关闭）

- `CACHE_DIR` 非空启用：磁盘 LRU（`Get` 命中刷新文件 mtime，淘汰按最近访问），上限 `CACHE_MAX_MB`（默认 64）。key = SHA-256(`CACHE_SCHEMA|voice|rate|volume|pitch|format|chunkBytes|chunkMaxRunes|text`)，其中 `rate` 用截断后的生效值、`voice` 用解析默认后的生效值；`CACHE_SCHEMA` 常量在清洗/切段/拼接规则变化时加一。
- 失败不缓存；流式请求在写响应的同时把整段音频攒进内存，全部成功后 `Put`（中途失败不落盘）。legado 本地已按「文本+语速+源」缓存，服务端缓存收益在换端/清缓存重听和多设备共用。
- flight 执行开头会做一次**缓存二次确认 `Get`**：若首个请求 miss 后、创建 flight 前另一请求刚 `Put` 完成，则 flight 不再调上游，直接以缓存音频完成；流式等待者返回 `Cached` 全量响应（`X-Cache: HIT`、带 `Content-Length`），非流式返回 `CacheHit=true`，不再 `Put`。
- `diskCache.Put` 临时文件使用唯一名 `key.<原子递增序号>.tmp`（保持 `.tmp` 后缀供淘汰跳过），再原子 rename 到 `key`；同 key 并发 Put 不产生交错文件。

### 4.5 同请求 single-flight 合并（flight）

- 目的：legado 段落流式朗读的 downloader 与 ExoPlayer `CacheDataSource` 会同时拉同一段（线上日志正常段落成对出现且开始时间重叠、`cache=MISS`），服务端按相同 key 合并为一次上游合成。
- key 与缓存 key 相同（`voice|rate|volume|pitch|format|chunkBytes|chunkMaxRunes|text`，**不含 `stream`**）；首个创建者决定执行模式（流式走现有 pipeline，非流式走逐段顺序合成），加入者按各自模式读取同一缓冲。`maxFlights = max(2, MAX_CONCURRENCY)`，仅**新 key**且 active flights 达上限时回退非共享直写/直算（保持现有行为与内存特性；已有 key 的 join 不受限）。
- 状态机（单把 `Synthesizer.flightMu` 守护 map 与每个 flight 的 `buf/err/done/closed/cacheHit/waiters/notify`；持锁段用局部闭包 + `defer Unlock`，锁内只做 append/快照拷贝/状态/关闭重建 notify，解锁后再做网络写、Cache.Get/Put、cancel、日志）：
  1. `joinFlight`：命中 `!done && !closed` → `waiters++`；否则新建（`waiters=1, notify`），解锁后 `go runFlight`。禁止加入 closed/done。
  2. waiter 句柄恰好一次 leave：`waiters--`；若 `waiters==0 && !done` → `closed=true`、从 map 删除、解锁后 `cancel()`（零 waiter 取消上游；首个客户端断开不影响其他 waiter）。`flightCtx = WithCancel(WithoutCancel(ctx))`，`runFlight` defer 调 `cancel()`。
  3. `flightWriter.Write` 锁内 append 并广播（关闭旧 notify 重建），不阻塞；flight closed/done 后返回 `errFlightClosed` 让执行收尾。
  4. waiter 读循环：锁内快照 `cacheHit/offset/len(buf)/done/notify`；先检查 `cacheHit`（命中返回 `Cached` 全量，不写字节），再拷贝新增字节到局部切片后解锁写网络/响应；无新字节则等 notify 或自身 ctx。
  5. 完成顺序：`runFlight` 开头二次缓存确认（独立 recover，panic 按 miss）→ 实际执行（流式/非流式复用 `runStream`/`runBuffered`，写入 `flightWriter`）→ 成功且 Cache 存在时锁外 `Cache.Put`（独立 recover，panic 只 WARN 不影响成功）→ `finishFlight(f, buf, cacheHit, err)` 在**同一锁段**写 `buf/cacheHit/err/done`、从 map 摘除、close notify 广播；幂等。流式 waiter 必须**先排空缓冲字节再观察 err**：flight 已产出字节后失败 → 所有流式 waiter 写出相同前缀并返回错误（httpapi `started=true` abort）；0 字节失败 → 所有流式 waiter 未写字节返回 `text/plain` 错误；非流式 waiter 不写字节直接返回 err。
  6. `runFlight` 顶层 `defer recover`：执行期 panic 转 `KindUpstream "上游合成失败：内部错误"` 并走同一 `finishFlight`，waiter 不挂死、进程不崩；`Cache.Get/Put` 经入口共用的 `safeCacheGet/safeCachePut` 各自独立 recover（覆盖直接与 flight 路径）。waiter 自身写客户端失败：leave 并返回 `normalizeWriteError` 的 `KindCanceled`，不影响其他 waiter。
- 缓存二次确认命中：在无任何字节产出前同一临界区置 `buf=缓存音频, cacheHit=true, done=true`；流式 waiter 每轮拷贝前检查 `cacheHit`，直接返回 `StreamResult{Cached: buf, CacheHit: true}`（`X-Cache: HIT`、带 `Content-Length`，无双写）；非流式返回 `CacheHit=true`。
- 合并共享的正常响应 `X-Cache` 仍为 `MISS`，`CacheHit=false`；`Result.Audio`/`StreamResult.Cached` 在共享/命中场景可能是只读共享切片，调用方不得修改。
- 内存与已知窗口：共享流式 flight 必须保留整段音频缓冲（后加入者从 offset 0 读取）；`maxFlights × 最长文本（8000 rune，mp3-hq 约 14–24MB/整段）` 约数十 MB，**该上界不含回退直写路径**（回退启用 Cache 时沿用现有全量保留）。接受极低概率同 key 重复合成/覆盖：全部 waiter 取消时旧 flight 可能在锁外 Put，新请求新建 flight；回退直写与新 flight 也可并存。唯一临时名保证缓存文件完整，不保证写入先后。

## 5. 配置项（flag 与环境变量二选一，flag 优先）

| 项 | 默认 | 说明 |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | 监听地址 |
| `DEFAULT_VOICE` | `edge-zh-CN-XiaoxiaoNeural` | 请求未带 voice 时使用；启动时由 `voiceid.Parse` 校验并归一化为 `edge-*`/`mili-*` 前缀形式 |
| `PROXY` | 空 | 透传给 `SetProxy` / `ListVoices` |
| `MAX_TEXT_RUNES` | 8000 | 超限 413 |
| `CHUNK_BYTES` / `CHUNK_MAX_RUNES` | 4096 / 500 | 切段上限 |
| `MAX_CONCURRENCY` | 1 | 全局上游并发（默认串行；多用户可调高） |
| `CHUNK_CONCURRENCY` | 1 | 流式预取 worker 数上限：预取 worker = `min(值-1, MAX_CONCURRENCY-1)`，默认 1 表示关闭预取；需同时调高 `MAX_CONCURRENCY` 才生效；非流式不受影响 |
| `QUEUE_TIMEOUT` / `CHUNK_TIMEOUT` / `DIAL_TIMEOUT` | 30s / 30s / 20s | 等位 / 单段合成 / 建连 |
| `RETRY_BUDGET` | 45s | 每请求/flight 失败重试时间预算（只计失败尝试耗时与退避，成功不扣；`tts.New` 对 ≤0 兜底 45s；顺序路径额外失败等待 ≤ 预算，并行预取并集 ≤ 2×预算） |
| `VOICE_CACHE_TTL` | 24h | 音色表缓存 |
| `CACHE_DIR` / `CACHE_MAX_MB` | 空 / 64 | 空 = 不缓存 |
| `AUTH_TOKEN` | 空 | 非空时要求 `Authorization: Bearer <token>`，失败 401 text/plain |
| `MILI_ENABLED` | `auto` | `auto`：依赖齐全自动启用/缺失降级；`on`：缺失报错；`off`：强制禁用（不探测库/模型） |
| `MILI_LIB_PATH` / `MILI_MODELS_DIR` | 空（自动） | 可选覆盖；库空时系统 `dlopen("libmili_ffi.so")`（真实探测），模型空时固定 `./models/mili`（校验 SHA256） |
| `MILI_USER_DICT_ZH` / `MILI_USER_DICT_EN` | 空 | 启动加载的运行时中/英发音词典 |
| `MILI_THREADS` | 2 | Rust 内部按句并行线程数 1–64 |
| `MILI_MAX_CONCURRENCY` | 1 | mili 独立并发闸门 |
| `MILI_TIMEOUT` | 60s | mili 单段合成超时；mili `RetryBudget = QUEUE_TIMEOUT + MILI_TIMEOUT + 5s` |
| `MILI_MAX_ATTEMPTS` | 1 | mili 单段最大尝试次数 1–8 |
| `MILI_MAX_TEXT_RUNES` | 2000 | mili 文本上限，实际取 `min(该值, MAX_TEXT_RUNES)`；超限 413 |
| HTTP 服务 | — | `ReadHeaderTimeout 10s`、`ReadTimeout 15s`（覆盖慢速 body）、`IdleTimeout 60s`、请求体上限 128KiB；响应阶段用 `http.ResponseController.SetWriteDeadline(now+30s)` 兜写阻塞 |

## 6. 代码结构与依赖

- 依赖：fork 版 `edge-tts-go`（`go.mod replace` 指向 fork 补丁分支的 commit 伪版本；补丁与 PR 说明都放 fork 仓库里，本仓库不复制源码、不建 `third_party`）；`github.com/ebitengine/purego v0.11.3`（加载 mili 原生库）；其余标准库 `net/http`（Go 1.22+ 路由）、`log/slog`。Go 模块版本 1.27（purego 要求 ≥1.25）；Rust 工具链 1.101.0。
- 结构：
  - `main.go`：配置解析、装配、启动与优雅关闭
  - `internal/tts`：清洗、切段、转义、拼接、缓存、并发/重试（`retry.go` 请求级预算/统一重试/attempt 日志）、single-flight（`flight.go`）编排。上游调用抽象为可注入接口 `streamer interface { Stream(ctx, text string, p Params) ([]byte, error) }`，真实实现包 `edge_tts`，测试注入阻塞/超时/各类错误/带 ID3 的假实现
  - `internal/voiceid`：统一 voice 前缀解析/归一化（`edge-*`/`mili-*`，无前缀拒绝）
  - `internal/voices`：DTO 映射（Edge 音色返回 `edge-*`）、缓存、single-flight、校验
  - `internal/httpapi`：`/tts`、`/voices`、`/healthz`、鉴权、错误格式化
- 测试：单测覆盖参数归一化（含 `speed`、`+`/空格、截断、`10.0`）、切段边界（实体跨边界、硬切、长句）、转义、错误响应契约（状态码 + `text/plain`）、ctx 超时后 goroutine 与许可回收、重试分类、ID3 剥离与拼接；并发测试带 `-race`；新增重试预算/截断判定/日志字段/合并共享（同 key 并发、流式边到边、二次缓存命中、取消、panic、有界回退、唯一临时文件）测试；`TestRealEdge` 真实调用（`-run RealEdge` 才跑）：单段、多段拼接、长文本、错误音色。

## 7. 已知限制与非目标

- 默认非流式：整段合成完成后一次性返回精确 `Content-Length`（legado 的流式朗读开关也能用，只是首字节 = 合成完成时间）。需要低首字节延迟时请求带 `stream=1`：服务端逐帧转发 Edge 音频帧（HTTP chunked）；缓存的音频（`X-Cache: HIT`）仍是完整响应。不做字幕/时间戳（原库丢弃 word boundary）。
- 语速上限 2.0x、下限 0.5x 是上游能力（实测截断），不是服务端选择；更高倍速超出本服务范围（legado 侧可用播放器倍速等其它手段）。
- 不做多用户配额/账号；`AUTH_TOKEN` 是唯一鉴权。不换 TTS 供应商；不支持自定义 SSML（原库只暴露 prosody 四参数，全部透传）。
- 上游限流/封禁/接口变更（Sec-MS-GEC 等）不可控：服务层做重试、校时和明确报错，接口变更需同步上游到 fork（`main` 分支 rebase/merge 上游后，补丁分支再变基）。
- MP3 跨段拼接存在编码器 delay 造成的微小接缝；若未来上游加 ID3/Xing 帧，剥离逻辑只处理 ID3v2，Xing 需届时处理。
- 重试预算是请求级“额外失败等待”上限：真实故障持续期间，单请求最坏多等约 `RETRY_BUDGET`（并行预取 ≤2×预算）后返回 502/504，legado 侧仍可能将该段按静音跳过或暂停（客户端行为）；日志可定位每次 attempt 与最终原因。
- single-flight 共享流式请求会保留整段音频缓冲，内存上界见 §4.5（不含满 flight 回退路径）；legado 重复请求共享同一方言/模式时收益最大，混合 stream/non-stream 时后加入者的首字节会延迟到首次缓冲产出；缓存二次确认命中流式响应带 `Content-Length` 属正常特例。


## 8. mili-tts 独立引擎（v0.5）

mili 作为**独立引擎**接入（不做 Edge fallback），Go 服务不引入 cgo、不运行 Python；Rust 侧编译为 cdylib，由 Go 用 `purego` 动态加载。接口留在 `internal/mili.Engine`，后续可把实现替换为 Go 1.28 `simd` 纯 Go 后端。

### 8.1 触发、协议与参数

- 音色统一使用引擎前缀（大小写敏感）：`edge-<Edge音色ID>` 走 Edge，`mili-<base>` 走 mili（`mili-suqing`、`mili-linxi`、`mili-luchuan`）；无前缀或前缀大小写不对返回 400。`voiceid.Parse` 是唯一解析入口，`Params` 保存 `Engine`、规范 `Voice` 与 `BaseVoice`；`voice` 缺省时先代入 `DEFAULT_VOICE` 再解析；`main` 启动校验 `DEFAULT_VOICE` 必须是 `edge-*` 或 `mili-*`，若为 mili 音色还需 mili 已启用且是上述三者之一。
- mili 参数：`format` 省略或 `wav`（其他 400）；`volume`/`pitch` 仅接受语义零值（解析后数值为 0，`0%`/`+0%`/`-0%`/`+0Hz` 等价），否则 400；`rate` 仍按全局规则归一化并映射到 `speed = 1 + rate%/100`（0.5–2.0）。
- 响应始终 `200 + audio/wav + 精确 Content-Length`，即使请求带 `stream=1` 也不 chunked；`format=webm` 对 mili 返回 400。mili 纯标点/无发音内容返回 400（不返回静音 WAV）。
- Legado 播放依据：`HttpReadAloudService` 走 Media3 ExoPlayer 按内容嗅探；其自身静音占位为 24kHz mono PCM16 WAV 且默认百度 TTS 用 `contentType: audio/wav`。mili 响应为同格式 WAV；Legado 的 `HttpTTS.contentType` 需留空、`audio/wav` 或 `audio/.*`（已有 `audio/mpeg` 源需独立建 mili 源或改成可匹配两者）。
- 模型清单与下载命令：`internal/mili/models.go` 维护固定 manifest（5 个模型 + LICENSE/NOTICE 的 URL/大小/SHA256）；`legado-tts download-mili-models [--models-dir DIR|-d DIR]` 原子下载（临时文件→`io.LimitReader(size+1)` 限量→校验→rename，已存在且校验通过则跳过）；目录优先级 flag > `MILI_MODELS_DIR` > `./models/mili`；`scripts/fetch-mili-models.sh` 保留给 Docker 构建 stage（同样校验 LICENSE/NOTICE 哈希）。服务启动时用 `VerifyModels` 按 `IsModel` 过滤校验 5 个模型文件的大小/SHA256（不会把错配/损坏模型或文档资产当模型）。
- 默认模型目录（`ResolveModelsDir(explicit)`）：显式 `MILI_MODELS_DIR`/flag 优先，否则固定 `./models/mili`（相对进程 cwd，单一默认值，不再有 `/models/mili` 等系统目录 fallback）；下载命令默认也写入该目录。启动时 `VerifyModels` 校验存在性/大小/SHA256。
- 原生库解析（`ResolveLibrary`）：显式 `MILI_LIB_PATH`/flag 优先（文件不存在报错）；否则用 `SystemLibraryAvailable` 真实探测系统加载器能否 `Dlopen("libmili_ffi.so")`（探测后立即 Dlclose），找不到返回 `ErrLibraryNotFound` 而非假可用；不枚举项目自定义系统路径。不再内嵌 `.so`、不写 `/tmp`/memfd：内存只增加系统加载器映射的外部 `.so` 代码页。系统加载的库指纹从 `/proc/self/maps` 解析实际路径后哈希（`parseMapsLibraryPath` 单测覆盖；读 maps/定位/哈希失败则启动报错，不回落常量缓存 namespace）。官方镜像把 `.so` 安装到 `/usr/local/lib/libmili_ffi.so` 并 `ldconfig`，`WORKDIR /app`、模型在 `/app/models/mili`，无需任何 `MILI_*` 环境变量自动启用。
- 启用逻辑：库可用且模型通过校验 → 自动启用；两者都未显式配置但默认缺失 → mili 禁用并记录 info 提示下载命令；显式配置的路径缺失/校验失败、只显式配一侧且另一侧默认也不可用、或 `DEFAULT_VOICE=mili-*` 但引擎未启用 → 启动报错。
- 缓存 key 包含 `namespace=mili:<sha256(库哈希 + 5 个模型文件 + 可选词典)>` 短指纹（系统加载器加载的库按 /proc/self/maps 实际路径哈希，显式路径按文件哈希）；Edge 无 namespace。缓存 key 的 `voice` 使用规范前缀值（`edge-...`/`mili-...`），本次统一前缀后无前缀旧 Edge 缓存不再命中（`golden` 回归测试已更新为 `396a84e5...`）；mili 共享磁盘缓存，模型/库升级自动失效旧 mili 缓存。WAV 缓存命中时用 `PrepareWAV` 复验，损坏缓存按 miss 重新合成（空/截断/坏 RIFF 不会直接返回）。

### 8.2 Rust 侧（`mili-ffi/`）

- 依赖钉死：`zh_frontend`/`en_frontend` = mili-tts `e993a998ac4ef55d090f2c5bd6f881749eac1f8a`（含 `neural-yomi`）；`chibi-core`/`chibi-tts` = `f0da3a1bb62d09ccec84401378bc63c64692b373`；`serde`；`Cargo.lock` 与 `rust-toolchain.toml`（1.101.0）提交；`crate-type=["cdylib"]`，`panic="unwind"`。
- 模型固定来自 HF `kevinzhow/mili-tts` tag `v0.3.3`（repo commit `c9bf052c...`），本地平铺文件名/SHA256：
  - `trunk.gguf` ← `mili-tts-zh-en/mili-tts-zh-en-v0.3.0-trunk-pn1p0-q8_0.gguf` `7d906c8c849f80d1bec8a5b61e368c3bcbd0ac3d2d1cdcf8dfcf5fe550d3b5a6`
  - `suqing.film.gguf` ← `...suqing-pn1p0-q8_0.film.gguf` `0bda8bbb64a0ef5a8d24eca13f08332145273f5da3faa57625a42e9263547c08`
  - `linxi.film.gguf` ← `...linxi-pn1p0-q8_0.film.gguf` `7165b0314f631c36df56e6b89367e212087c939e13638d444d749d0fd1bae85b`
  - `luchuan.film.gguf` ← `...luchuan-pn1p0-q8_0.film.gguf` `6e58988e787758a763e47332b47d80ca2c78d8492eabbaed4d6e4835bc118df6`
  - `yomi.gguf` ← `mili-yomi-zh/mili-yomi-zh-q8_0.gguf` `3b0047ca00e52fbb7b19c74f8d8ccabff23720aa92dfbd1479df695614a54003`
  - 下载/校验脚本 `scripts/fetch-mili-models.sh`（Docker 构建用）；`internal/mili/models.go` 有同样的 manifest 供二进制 `download-mili-models` 命令与启动 `VerifyModels` 使用；`LICENSE`/`NOTICE` 拷入镜像。模型清单：`trunk.gguf`、`yomi.gguf`、`suqing/linxi/luchuan.film.gguf` + `LICENSE`/`NOTICE`。
- 内存：模型读入自有的 32-byte 对齐缓冲 `AlignedBytes`；`LoadedTrunk`/`LoadedFilm` 用 `ManuallyDrop` 显式按「先 model/adapter、后 bytes」析构，`mili_destroy` 正常释放不泄漏。
- 引擎 `MiliEngine { inner: EngineInner }`；`EngineInner` 通过编译期 `Send + Sync` 断言，合成路径对前端/模型只读，无全局 Mutex，`MILI_MAX_CONCURRENCY>1` 时多个请求真正并行（内部再按 `MILI_THREADS` 分句并行；总线程约为二者乘积，不要在小主机上同时调大）。FFI 边界 `catch_unwind` 捕获 panic 转为错误码，不影响后续调用。
- 文本处理：Rust 内部用 `web/wasm/src/bilingual.rs`（v0.3.3 拷贝）按 zh≤60/en≤180/cs≤120 切句 + `ZhFrontend`/`EnFrontend`/`MiliYomiZh` 音素化；每句有效语速 `clamp(user_speed * default_speed, 0.25, 4.0)`（default zh=0.98/en=0.92/cs=0.95）；`seed=0`；`pitch_shift` 必须 finite（HTTP 层固定 0）；按 `threads` 分批 `std::thread::scope` 并保持顺序；每句 `limit_peak` 后转 PCM16，最终拼为单个 44 字节头 canonical WAV（24kHz mono PCM16）。无可发音句子/未知 voice/未知 symbol/非法参数 → `MILI_ERR_INVALID`；模型加载 → `MILI_ERR_MODEL`；非有限样本/内部合成 → `MILI_ERR_SYNTH`；worker panic → `MILI_ERR_PANIC`；取消 → `MILI_ERR_CANCELLED`。
- C ABI：`mili_abi_version`、`mili_create(models_dir, ud_zh, ud_en, threads, err_buf, err_cap)`、`mili_destroy`、`mili_voices(engine, out_buf, out_cap)`（返回所需字节数含 NUL，cap 不足不写入）、`mili_synthesize(..., text_ptr/len, voice, speed, pitch_shift, seed, cancel, out_buf, out_len, err_buf, err_cap)`（错误时保证 `*out_buf=NULL,*out_len=0`，成功分配 `Box<[u8]>`）、`mili_cancel_*`、`mili_free_buffer(ptr,len)`（按精确 slice 重建释放）。所有 FFI 边界 `catch_unwind` + 捕获错误码；错误缓冲 UTF-8 字符边界截断。
- 取消：`MiliCancel` 内 `AtomicBool`；Go watcher 在 `ctx.Done()` 调用 `mili_cancel_request`，Rust 在句子/批次之间检查；粒度 = 当前批次句子完成前，不可中断单句模型推理。

### 8.3 Go 侧（`internal/mili`、`internal/tts`、`internal/httpapi`、`internal/voices`、`main.go`）

- `purego v0.11.3`（`go.mod` go 1.27；Linux amd64/arm64，`Dlopen RTLD_NOW|RTLD_LOCAL`；`Open` 对 `RegisterLibFunc` 缺符号 panic 做 recover 转 error，校验 ABI=1、必需音色、模型缺失失败）。Go 签名用 `*byte`/`**byte`/`*uintptr`/`float32`；字符串 NUL 字节切片调用期间 KeepAlive；text 调用内复制；输出 `unsafe.Slice` 拷贝后 free，上限 256MiB 防异常长度。
- `Service.Close`：`sync.Once` 保证 `mili_destroy` 最多一次；跟踪 in-flight，`closeTimeout` 默认 5s 可注入；超时跳过 destroy/`Dlclose` 并返回 `CodeClosed`，进程退出回收；`Healthy()` 在关闭前表示已加载。
- 参数/格式：`FormatWAV`，`Params.ContentType` 返回 `audio/wav`；`PrepareWAV` 严格校验 canonical 44 字节 RIFF/WAVE/fmt PCM mono 24k 16bit/data 长度（拒绝额外块/截断）；`prepareChunkForFormat` 统一 MP3/WAV/WebM；`runBuffered` WAV 逐 chunk 校验后收集 PCM，最终写单一 WAV 头；`SynthesizeStream` 对 WAV 委托 `Synthesize`（缓存命中返回 `Cached`，未命中整段写一次），`streamingAttempt` 非流式回退对 WAV 防御报错；`stream=1` 的 mili 请求在 HTTP 层始终走 `Synthesize + writeFullAudio`。
- `Streamer` 接口改为纯文本：三处 `EscapeSSML` 移除（`synthOne`/`runStream`/`streamChunksPipelined` chunk0），`EdgeStreamer.run` 内统一转义并保留 `EdgeStreamer` 转义单测。
- `Synthesizer.Config` 新增 `MaxAttempts`（≤0 默认 8；`runChunkAttempts` 使用）与 `CacheNamespace`（非空才加入 cache key）；mili 配置 `MaxConcurrency=MILI_MAX_CONCURRENCY`、`ChunkConcurrency=1`、`MaxTextRunes=min(MILI_MAX_TEXT_RUNES,MAX_TEXT_RUNES)`、`ChunkTimeout=MILI_TIMEOUT`、`RetryBudget=QUEUE_TIMEOUT+MILI_TIMEOUT+5s`（避免排队后首次 attempt 被预算截断）、`MaxAttempts=MILI_MAX_ATTEMPTS`（默认 1）、`CacheNamespace=mili:<fingerprint>`；Edge 配置不变。
- `MiliStreamer` 实现纯 `Streamer`（不实现 `StreamingStreamer`）：直调时也校验 `FormatWAV`、零值 volume/pitch 与可解析 rate，否则 400；使用 `Params.BaseVoice`（已由 `voiceid.Parse` 去前缀）、`speed=1+rate%/100`、plain text、seed=0；错误映射：ctx DeadlineExceeded→`KindTimeout`、Canceled→`KindCanceled` 优先于 Rust 错误码；`CodeInvalid`→`KindBadRequest`，`CodeCancelled`→`KindCanceled`，`CodeTimeout`→`KindTimeout`，其余→`KindUpstream`。
- HTTP：`Config` 保留 `Synthesizer`（Edge），新增可选 `MiliSynthesizer`、`MiliVoices`、`MiliMaxTextRunes`；`mili-*` 未启用返回 400 明确提示，未知后缀 400；mili 文本超过有效上限 413；`/healthz` 新增 `mili` 对象；`/voices` 通过 `voices.NewWithStatic(fetch, ttl, static)` 合并静态音色：Edge fetch 失败且无旧表时仅返回静态表并进入 `staticOnly`，`Check` 对静态命中 known=true、未命中 known=false 放行 Edge，按 `min(ttl, 30s)` 后台重试 Edge，避免 24h 误杀 Edge 请求；Edge fetch 成功时静态音色去重合并，Edge 优先。
- `main.go`：新增子命令 `download-mili-models [--models-dir/-d DIR]`（目录 flag > `MILI_MODELS_DIR` > `./models/mili`，`signal.NotifyContext` 支持中断，打印进度与校验结果）与 `preset`（生成 legado 可导入最小 HttpTTS JSON，见 §2）；严格解析 `MILI_*`（`MILI_ENABLED` 支持 auto/on/off；非法整数/时长在对应 flag 未显式覆盖时报错，flag 优先）；决策逻辑抽为 `resolveMiliRuntime` 纯函数并做表驱动测试：`off` 强制禁用；`auto` 默认依赖缺失（库或模型）禁用并在日志输出 `lib_err`/`models_err` 原因，显式路径错误/模型校验失败报错；`on` 缺任何依赖报错；`DEFAULT_VOICE` 启动时校验 `edge-`/`mili-` 前缀并归一化，为 mili 但未启用报错，启用后按 `eng.Voices()` 校验 base 存在；`Engine` 指纹由库哈希+模型/词典文件哈希组成；关闭时 `srv.Shutdown` 后 `Engine.Close`（best effort，超时跳过 destroy/`Dlclose`、`sync.Once` 不重试，进程退出由 OS 回收；`httpapi` 通过 `MiliHealthy` 使用引擎真实 `Healthy()` 填 `mili.ready`）。

### 8.4 构建、部署、测试与限制

- Rust 构建：`mili-ffi/` crate 固定 rev/Cargo.lock/rust-toolchain 1.101.0；Docker 用 `--platform=$BUILDPLATFORM rust:1.101.0-bookworm`，amd64 用本机 gcc，arm64 安装 `gcc-aarch64-linux-gnu` 并设 cargo linker/CC 交叉编译 `aarch64-unknown-linux-gnu`；模型 stage 用 `scripts/fetch-mili-models.sh` 下载校验并拷贝 LICENSE/NOTICE。
- 运行镜像：因 purego 在 Linux `!cgo` 下链接 `libdl.so.2`，**全量切换为 glibc 的 `debian:bookworm-slim`**（与 Rust builder 同 bookworm 避免 GLIBC 不匹配），安装 `ca-certificates`、`libgcc-s1`，创建 uid/gid 65532 用户与 `/cache`；最终镜像复制 Go 二进制、`/usr/local/lib/libmili_ffi.so` 并执行 `ldconfig`，复制模型到 `/app/models/mili`（`WORKDIR /app`，默认 `./models/mili` 命中），**默认不设任何 MILI env**，通过系统动态加载器自动找到库并启用 mili。不能用 distroless/static 或 Alpine/musl runtime。
- CI：test job 跑 `cargo build/test --locked --release`（无模型单测）、下载校验模型后带 `MILI_TEST_MODELS_DIR` 跑 Rust 模型 smoke（suqing + 并发 suqing/linxi）、`go vet/test -race/build`（`internal/mili` fake C 包含真实 `mili_ffi.h`，校验参数顺序/分配长度释放/缺符号 recover/取消/Close；download/verify/resolve/parseMaps/决策真值表单测）、`CGO_ENABLED=0 go test ./internal/mili`（purego 无 cgo 路径）、真实 `.so`+模型的 Go `RealEngineSmoke`（三音色）、`download-mili-models` 命令 smoke；docker job 用 buildx 分别构建 amd64/arm64 并**在两个架构上做真实容器 smoke**（不设置 `MILI_LIB_PATH`/`MILI_MODELS_DIR`，验证 `/usr/local/lib/libmili_ffi.so` + `/app/models/mili` 默认目录自动启用；`/healthz` mili enabled/ready，三个 `mili-*` 音色 `stream=1` 均返回 200 audio/wav + 精确 Content-Length + RIFF；另做 amd64 负路径容器 smoke：`-w /tmp` 缺模型、`MILI_ENABLED=off` 都应 `mili.enabled=false` 且服务正常；arm64 走 QEMU）；release workflow 同样配置 QEMU 以执行目标架构 runtime stage。GHCR 多架构构建保持不变。
- 测试覆盖：voiceid 前缀解析（无前缀/大小写/非法 base 拒绝）、参数矩阵、PrepareWAV 字段级、多段 WAV 合并/缓存/flight、`SynthesizeStream` WAV 委托、`MiliStreamer` 映射/取消/超时、Edge Streamer 转义、缓存 key golden+namespace、voices 静态回退/30s 重试/Check、HTTP mili 路由/content-type/content-length/健康检查校验；Rust 无模型 ABI/voices/effective speed/空 WAV/取消测试，带模型 smoke 覆盖 suqing 合成 + 并发 suqing/linxi；Go `RealEngineSmoke` 覆盖三音色；容器 smoke 覆盖 amd64/arm64 三音色；main MILI 严格解析/默认音色校验；legado 真机按段播放/拖动/`.mp3` 缓存嗅探验证项（需人工在目标 legado 版本确认）。
- 非目标/限制：mili 无 MP3/Opus/WebM/流式 WAV；WAV 体积约 MP3 8 倍（24kHz PCM16 48KB/s），默认 mili 文本上限 2000 rune 控制单段内存/缓存；`mili.ready` 表示引擎已加载且未关闭（非主动合成探活）；Rust panic/segfault 仍可能影响进程（FFI catch_unwind 捕获 Rust panic；原生库 segfault 无法捕获）；原生库依赖系统动态加载器搜索路径（Docker 镜像已安装到 `/usr/local/lib` 并 `ldconfig`；源码部署需安装到系统库路径、设 `LD_LIBRARY_PATH` 或 `MILI_LIB_PATH`）；Go 1.28 `simd` 后端为后续独立迭代，不在此 PR；Dockerfile 的多架构 Rust 交叉编译要求构建平台为 amd64（或原生 arm64 构建 arm64），非 amd64 构建平台交叉编译 amd64 会明确失败。
