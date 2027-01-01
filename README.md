# legado-tts

给开源阅读 App「legado」用的在线朗读 TTS Web 服务：Go 服务，内置微软 Edge 朗读接口（通过 [edge-tts-go](https://github.com/wujunwei928/edge-tts-go) 的 [fork](https://github.com/everyx/edge-tts-go)），并可选加载原生 mili-tts 引擎（Rust cdylib，经 purego 加载，输出 24kHz WAV）。设计与决策依据见 [DESIGN.md](DESIGN.md)。

## 在 legado 里配置

「我的 → 朗读引擎 → 新建」：

**推荐（GET）**，URL 填：

```
http://HOST:8080/tts?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}
```

需要固定音色/音量/音调时加参数：`&voice=zh-CN-YunxiNeural&volume=+0%25&pitch=+0Hz`（`%` 在 URL 里要写成 `%25`）。
`contentType` 留空或填 `audio/.*`；`concurrentRate` 保持 `0`。

### 使用 mili 引擎（可选）

服务端启用 mili 后，把 `voice` 改成 `mili-suqing`、`mili-linxi` 或 `mili-luchuan` 即可，例如：

```
http://HOST:8080/tts?text={{encodeURIComponent(speakText)}}&voice=mili-suqing&speed={{speakSpeed}}
```

- mili 只输出 `audio/wav`，`format` 省略或 `wav`；不支持 `mp3/mp3-hq/webm`，也不支持非零 `volume`/`pitch`（返回 400）；默认 `speed` 范围仍按全局截到 0.5x–2x。
- Legado 的 `HttpTTS.contentType` 若填写则必须能匹配 `audio/wav`（留空、`audio/wav` 或 `audio/.*`）；`legado-tts preset` 生成的预设不写这个选填字段，因此无需配置正则。已有 Edge 源若写死 `audio/mpeg`，请**单独建一个 mili 源**，或把该正则改成 `audio/(mpeg|wav)`。
- `stream=1` 对 mili 仍返回**完整 WAV + 精确 `Content-Length`**（不 chunked），避免 WAV 多段/流式头问题；Edge 的 `stream=1` 行为保持不变。
- **模型下载命令**：`./legado-tts download-mili-models [--models-dir DIR]`（或 `-d DIR`）下载并校验 trunk/yomi/3 个 film 及 LICENSE/NOTICE；目录优先级为 `--models-dir`/`-d` > `MILI_MODELS_DIR` > `./models/mili`。重复执行会跳过已通过 SHA256 的文件；也可继续使用 `scripts/fetch-mili-models.sh`。官方镜像内模型为只读，容器里跑下载命令需挂载可写目录或改 `--models-dir`。
- **原生库与默认启用**：官方镜像把 `libmili_ffi.so` 安装到系统库路径 `/usr/local/lib/libmili_ffi.so` 并执行 `ldconfig`，模型文件放在 `/app/models/mili`，镜像 `WORKDIR /app`，默认目录即 `./models/mili`。因此**官方镜像不需要设置 `MILI_LIB_PATH` 或 `MILI_MODELS_DIR`**，系统动态加载器找到库且模型校验通过时 mili 自动启用。
  - 模型目录只有两条规则：显式 `MILI_MODELS_DIR`/`--mili-models-dir`（或下载命令的 `--models-dir`）优先，否则固定 `./models/mili`（相对进程当前目录）；没有其他系统目录 fallback。默认模型缺失/校验失败时 `auto` 模式禁用 mili 并在日志给出 `lib_err`/`models_err` 原因与下载提示；显式指定的目录不完整/校验失败时启动报错。
  - **开关**：`MILI_ENABLED=auto|on|off`（flag `--mili-enabled`）：`auto`（默认）按库+模型可用性自动启用或降级；`on` 要求依赖齐全否则启动报错；`off` 强制禁用（不再探测库/模型，`DEFAULT_VOICE=mili-*` 时报错）。
  - 原生库只有两条规则：显式 `MILI_LIB_PATH` 优先；否则直接交给系统动态加载器 `dlopen("libmili_ffi.so")`（走 `LD_LIBRARY_PATH`、`/etc/ld.so.cache` 和系统默认库目录）。不再内嵌 `.so`，也不维护额外的 `/usr/local/lib/mili` 等项目自定义搜索路径。
  - 源码构建：`go build -o legado-tts .`；运行前把 `mili-ffi/target/release/libmili_ffi.so` 安装到系统库路径（如 `cp ... /usr/local/lib/ && ldconfig`）、用 `LD_LIBRARY_PATH` 指向它，或显式设置 `MILI_LIB_PATH`。
  - 不把 `.so` 写入 `/tmp`、不做 memfd/嵌入临时副本，内存只包含系统动态加载器映射的外部 `.so` 代码页；升级 `.so` 后重新 `ldconfig` 或替换文件即可，缓存指纹按 `/proc/self/maps` 中实际库路径重算；若无法从 `/proc/self/maps` 定位/哈希系统库则启动报错（不会静默复用旧缓存 namespace）。
  可选环境变量：`MILI_ENABLED`(auto)、`MILI_USER_DICT_ZH`、`MILI_USER_DICT_EN`、`MILI_THREADS`(2，Rust 内部分句线程)、`MILI_MAX_CONCURRENCY`(1，请求级并发；与 `MILI_THREADS` 同时调大会按乘积开线程，小主机建议保持默认)、`MILI_TIMEOUT`(60s)、`MILI_MAX_ATTEMPTS`(1)、`MILI_MAX_TEXT_RUNES`(2000，实际取它与 `MAX_TEXT_RUNES` 的较小值)。

**长文本（POST，URL 选项）**，绕过 GET URL 长度限制，加 `"stream":1` 边合成边播放（首字节更早，无需等整段合成完）：

```
http://HOST:8080/tts,{"method":"POST","body":{"text":{{JSON.stringify(speakText)}},"speed":{{speakSpeed}},"stream":1}}
```

**鉴权**：服务端设了 `AUTH_TOKEN` 时，引擎的 `header` 填 JSON 对象：

```
{"Authorization":"Bearer <AUTH_TOKEN>"}
```

### 生成可导入预设（命令）

`legado-tts preset` 生成 legado 可直接导入的交互式 HttpTTS 预设：在 legado 里长按（当前上游版本点击也会）弹出表单，可下拉切换音色、输入 `Token`；`url` 通过 `source.getLoginInfoMap().get('音色')` 读取当前选择，`header` 用内联 JS 按 `Token` 动态生成 `Authorization: Bearer ...`。

```bash
# token 建议走环境变量，避免留在 shell 历史
AUTH_TOKEN=... legado-tts preset \
  --base-url https://tts.lichi.tech \
  --voices zh-CN-XiaoxiaoNeural,zh-CN-YunxiNeural,mili-suqing,mili-linxi,mili-luchuan \
  --voice mili-suqing -o legado-preset.json
```

| 参数 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `--base-url` | 否 | `http://localhost:8080` | 服务根地址；只接受 http/https，末尾 `/` 和 `/tts` 会归一化，不能带查询/片段/逗号 |
| `--voices` | 否 | `zh-CN-XiaoxiaoNeural,zh-CN-YunxiNeural,mili-suqing,mili-linxi,mili-luchuan` | 长按弹窗里 `音色` 下拉的选项（逗号分隔，校验 `^[A-Za-z0-9-]{2,64}$`，自动去重） |
| `--voice` | 否 | `--voices` 第一项 | 默认选中的音色；不在 `--voices` 中会自动补入首位 |
| `--token` | 否 | 环境变量 `AUTH_TOKEN`（没有则为空） | 写入 `Token` 密码框默认值；为空时不预填，用户可在 legado 弹窗中填写。显式 `--token=` 可覆盖环境变量强制清空 |
| `-o`, `--output` | 否 | 标准输出 | 原子写入文件（同目录临时文件+rename），拒绝符号链接/目录；类 Unix 上权限为 `0600`（Windows 只支持只读位）。含 token 时勿提交/分享；脚本重定向到文件时请用 `umask 077` 或事后 `chmod 600` |

- 生成的单个引擎 JSON 只包含必要项：`name`（`legado-tts（长按设置）`）、`url`、`header`（内联 JS，按 `Token` 动态生成；空 Token 返回 `{}`）、`loginUi`（`音色` select 与 `Token` password 两项）、`loginUrl`（`syncVoiceVar()`/`login()` 把当前音色写入 `sourceVariable`）。不写 `contentType`/`concurrentRate`/`pauseDuration`/`id` 等选填字段；legado 的 `contentType` 为空时不做正则校验，Media3 按内容嗅探 MP3/WAV。
- `音色` 选项使用完整音色 ID（`mili-*` 自动走 mili 引擎，其余走 Edge），内部不单独区分 engine/voice；`Token` 在服务端启用 `AUTH_TOKEN` 时必填，否则可留空。
- 切换音色时 `音色` select 的 `action` 会调用 `syncVoiceVar()` 更新 `sourceVariable`，`loginUrl` 里的 `login()` 也会同步；legado 的 TTS 文件缓存 key 包含 `sourceVariable`，因此换音色后不会命中旧音色的缓存。切换音色后请点弹窗右上角确定保存；若使用 legado 的「清除登录信息」，清除后重新选择音色并确定一次。
- 重新导入同一预设会新增同名引擎（预设不带 `id`），不会覆盖旧的；建议先在 legado 里删除旧引擎再导入，避免选到带旧 Token 的旧引擎。
- 导入入口：「我的 → 朗读引擎 → 右上角菜单 → 本地导入/在线导入」；编辑页右上角「粘贴源」也接受单个 JSON 对象。
- Docker 镜像同样支持：
  ```bash
  umask 077
  docker run --rm -e AUTH_TOKEN ghcr.io/everyx/legado-tts:latest preset --base-url https://tts.example.com > legado-preset.json
  ```
  不传 `-o` 时写标准输出；shell 重定向生成文件的权限由宿主机 umask 决定，含 token 时务必用 `umask 077` 或事后 `chmod 600`。

### 语速说明

legado 的 `speakSpeed` 范围 5–50（10 = 1.0x）。服务端映射 `rate = (speed-10)*10%`，但微软接口实际只生效 **0.5x–2x**（0.5x 以下、2x 以上被截断），所以 legado 滑条调到 2x 以上效果不变，不会报错。

### 从旧版 mili 镜像/配置迁移

本版本（相对上一版 mili 集成）调整了官方镜像内路径和自动启用语义：

| 项 | 旧 | 新 |
|---|---|---|
| 原生库 | `/usr/local/lib/mili/libmili_ffi.so`（需 `MILI_LIB_PATH`） | `/usr/local/lib/libmili_ffi.so`（`ldconfig` 收录，系统加载器自动找到） |
| 模型目录 | `/models/mili`（需 `MILI_MODELS_DIR`） | `/app/models/mili`（`WORKDIR /app`，默认 `./models/mili`） |
| 启用方式 | 两个 env 都设置才启用 | 默认 `MILI_ENABLED=auto` 自动启用/降级；可用 `on`/`off` 显式控制 |

- 若旧 compose/systemd 里写死了 `MILI_LIB_PATH=/usr/local/lib/mili/...` 或 `MILI_MODELS_DIR=/models/mili`，升级后请删掉（用新默认）或改成新路径；旧路径不存在会在显式配置时启动报错。
- 旧版挂在 `/models/mili` 的模型卷需改挂到 `/app/models/mili`；否则会使用镜像内置模型或按默认目录缺失降级。
- mili 缓存 namespace 加入库哈希格式，升级后旧 mili 磁盘缓存条目自然失效，首次请求会重新合成（Edge 缓存不受影响）。

## 接口

| 接口 | 说明 |
|---|---|
| `GET/POST /tts` | 合成音频。参数：`text`（必填）、`voice`（`mili-*` 走 mili 引擎，否则走 Edge）、`rate`（如 `+10%`）、`speed`（legado 倍速，10=1.0x，与 `rate` 互斥）、`volume`、`pitch`（如 `+10Hz`/`-5%`）、`format`（Edge：`mp3` 默认 / `mp3-hq` / `webm`；mili：`wav` 默认且唯一）、`stream`（`1`/`true` Edge 边合成边返回 chunked 流；mili 仍返回完整 WAV，默认整段返回）。POST 支持 JSON 或表单 |
| `GET /voices` | 音色列表（JSON，可加 `locale=zh-CN`、`q=` 过滤；启用 mili 时包含 `mili-*` 静态音色） |
| `GET /healthz` | 健康检查；`mili` 对象包含 `enabled/ready/inflight/queued/flights/waiters` |

成功响应：`200`，Edge 为 `Content-Type: audio/mpeg`（或 `audio/webm`），mili 为 `audio/wav`，均带精确 `Content-Length`（Edge 的 `stream=1` 未命中缓存时为 chunked 无 `Content-Length`）；失败响应：非 2xx + `text/plain; charset=utf-8` 的中文提示（legado 会把正文显示到日志/弹窗）。

## 运行

```bash
go build -o legado-tts .
./legado-tts --listen-addr :8080 --default-voice zh-CN-XiaoxiaoNeural
```

Docker 镜像发布在 `ghcr.io/everyx/legado-tts`（tag：`latest`、`1.2.3`、`1.2`、`1`，支持 linux/amd64 与 arm64）：

```bash
docker run -d --name legado-tts -p 8080:8080 ghcr.io/everyx/legado-tts:latest
```

### 磁盘缓存（可选）

`CACHE_DIR` 非空才启用（默认关闭），按「音色/语速/音量/音调/格式/文本」做 key 缓存整段音频，上限 `CACHE_MAX_MB`（默认 64，按最后修改时间淘汰最旧文件）。

镜像基于 Debian bookworm-slim，以非 root 用户运行（uid/gid 均为 `65532`）；因为 purego 需要 glibc/libdl 动态加载，**不再使用 distroless/static 或 Alpine/musl 运行时**。启用缓存时该目录必须对 65532 可写，否则服务启动即报错退出。镜像已预建 `/cache` 并归属 65532，可直接挂卷：

```bash
# 命名卷（推荐，目录归属由镜像继承）
docker run -d --name legado-tts -p 8080:8080 \
  -e CACHE_DIR=/cache -e CACHE_MAX_MB=256 \
  -v legado-tts-cache:/cache \
  ghcr.io/everyx/legado-tts:latest

# 宿主机目录（需先 chown 给 65532）
mkdir -p /opt/legado-tts/cache && chown -R 65532:65532 /opt/legado-tts/cache
docker run -d --name legado-tts -p 8080:8080 \
  -e CACHE_DIR=/cache -v /opt/legado-tts/cache:/cache \
  ghcr.io/everyx/legado-tts:latest
```

命中缓存的响应带 `X-Cache: HIT`（流式请求命中缓存时回退为带 `Content-Length` 的完整响应）；合成失败不写缓存。缓存临时文件使用唯一名后原子替换，同 key 并发写不交错。

配置项均可用同名环境变量（`flag` 优先）：`LISTEN_ADDR`、`DEFAULT_VOICE`、`PROXY`、`MAX_TEXT_RUNES`(8000)、`CHUNK_BYTES`(4096)、`CHUNK_MAX_RUNES`(500)、`MAX_CONCURRENCY`(1)、`CHUNK_CONCURRENCY`(1)、`QUEUE_TIMEOUT`(30s)、`CHUNK_TIMEOUT`(30s)、`RETRY_BUDGET`(45s)、`DIAL_TIMEOUT`(20s)、`VOICE_CACHE_TTL`(24h)、`CACHE_DIR`（空=不缓存）、`CACHE_MAX_MB`(64)、`AUTH_TOKEN`；mili 相关（均可选，通常无需设置）：`MILI_ENABLED`(auto)、`MILI_LIB_PATH`、`MILI_MODELS_DIR`、`MILI_USER_DICT_ZH`、`MILI_USER_DICT_EN`、`MILI_THREADS`(2)、`MILI_MAX_CONCURRENCY`(1)、`MILI_TIMEOUT`(60s)、`MILI_MAX_ATTEMPTS`(1)、`MILI_MAX_TEXT_RUNES`(2000)。

### mili 缓存与限制

- mili 缓存 key 额外包含 `mili:<模型/词典/libmili_ffi.so 指纹>`，升级模型或原生库后旧缓存自动失效，不影响 Edge key。
- mili 单次请求文本上限默认 2000 字（`MILI_MAX_TEXT_RUNES`，实际取它与 `MAX_TEXT_RUNES` 的较小值），超限返回 413；24kHz PCM16 WAV 约 48KB/s，长段落体积明显大于 MP3。
- mili 纯标点/无可发音内容返回 400，不返回静音 WAV；`MILI_MAX_ATTEMPTS` 默认 1（本地引擎失败不长时间重试）。
- mili 通过 Edge 不可达时 `/voices` 仍返回静态 `mili-*` 音色并以 30s 短间隔后台重试 Edge 列表；音频请求中 Edge 音色校验不会被静态回退误杀。
- mili 的原生引擎接口留在 `internal/mili.Engine`，后续可替换为 Go 1.28 `simd` 实现，HTTP/缓存/路由层不感知。

### 重试、合并与日志

- **请求级重试预算 `RETRY_BUDGET`（默认 45s）**：瞬时上游/连接错误（含超时、429；403 最多重试 1 次）在预算内按指数退避 + ±20% jitter 重试，只计失败尝试耗时与退避、成功不计入；每次尝试超时同时受 `CHUNK_TIMEOUT` 与剩余预算约束。最坏失败等待：顺序路径 ≤ `RETRY_BUDGET`，流式并行预取 ≤ 2×`RETRY_BUDGET`（默认约 90s，仍低于 legado 300s 读超时；若 `RETRY_BUDGET` 调到 >140s 则不再保证）。因预算耗尽新段首次尝试也可能被截断，属硬上界取舍。
- **同请求 single-flight**：相同 key 的并发请求（legado 段落流式朗读常见重复拉取）合并为一次上游合成，流式等待者边到边写；首个创建者决定流式/非流式执行方式。正常合并共享响应 `X-Cache: MISS`；flight 创建时二次缓存确认命中则返回完整 `X-Cache: HIT`（带 `Content-Length`）响应。共享流式请求会保留整段音频缓冲（最多 `max(2, MAX_CONCURRENCY)` 个 flight，超出回退直写，不新增内存上限）。
- **日志**：失败请求/attempt 以 WARN 结构化记录 `req`（key 前 12 位）、`chunk`、`attempt`、`kind`、`msg`、`err`（底层错误，单行截断 ≤400 rune）、`elapsed_ms`、`retry_in_ms`、`runes`、`stream`、`format`、`voice`、`rate`、`bytes`；不记录正文；重试恢复记 INFO。

运行前提：主机时钟用 NTP 同步（微软 Sec-MS-GEC 校验依赖时钟）；若放在公网请设 `AUTH_TOKEN` 并建议反代 HTTPS。

## 开发

```bash
# Go 测试（默认使用 gcc 现场编译 internal/mili/testdata/fake_mili.c 验证 purego ABI，不依赖 Rust 工具链）
go test -race ./...

# Rust 侧构建与单测
cargo build --locked --release --manifest-path mili-ffi/Cargo.toml
cargo test --locked --release --manifest-path mili-ffi/Cargo.toml

# 真实调用 Edge / mili 的集成测试
REAL_EDGE=1 go test ./internal/tts -run RealEdge -v
MILI_REAL_LIB=$PWD/mili-ffi/target/release/libmili_ffi.so \
MILI_TEST_MODELS_DIR=/path/to/models go test ./internal/mili -run RealEngineSmoke -v
go run . download-mili-models --models-dir /path/to/models
go build -o legado-tts .
# 或把 .so 安装到系统库路径并 ldconfig，或设置 MILI_LIB_PATH
LD_LIBRARY_PATH=$PWD/mili-ffi/target/release \
  MILI_MODELS_DIR=/path/to/models ./legado-tts
```

发版走 Conventional Commits + release-please：合并 release PR 后自动打 tag/生成 CHANGELOG，并由 GitHub Actions 构建多架构镜像推送到 GHCR。CI（`.github/workflows/ci.yml`）在 push 与 PR 上跑 Rust `cargo build/test`（含下载校验模型后的真实模型 smoke）、`go vet`、`go test -race`、`CGO_ENABLED=0 go test ./internal/mili`、真实 `.so` Go smoke、`download-mili-models` 命令 smoke，以及 amd64/arm64 容器 smoke（不设 `MILI_*` 环境变量，验证镜像内系统库路径 + 默认模型目录自动启用，三音色校验 WAV 与精确 Content-Length；另有缺失模型降级、`MILI_ENABLED=off` 负路径 smoke）。

依赖的 edge-tts-go 补丁在 fork `github.com/everyx/edge-tts-go` 的 `feat/context-timeout` 分支（`go.mod` 通过 `replace` 指向该提交），补丁说明见下：

- `StreamContext(ctx)`：context 取消/超时即关闭连接并回收 goroutine（原 `Stream()` 保留）。
- 握手失败保留 HTTP 响应，校正时钟并返回带状态码的 `HandshakeError`。
- `GetUnixTimestamp` 读时钟偏移加锁，修数据竞争。
- `ListVoicesContext(ctx, proxy)`。
- `StreamContextTo(ctx, w io.Writer)`：把音频帧按到达顺序写入 `w`，供服务端边合成边返回（`stream=1`）。
- `Session`：可复用的 WebSocket 连接，同一条连接顺序发起多次合成，服务端用它做连接池，省掉每次请求的握手延迟。
