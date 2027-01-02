# legado-tts

给开源阅读 App「legado」用的在线朗读 TTS 服务。Go 服务内置微软 Edge 朗读接口（通过 [edge-tts-go](https://github.com/everyx/edge-tts-go) 的 [fork](https://github.com/everyx/edge-tts-go) 接入），并可加载原生 mili-tts 引擎（Rust 编译的本地动态库，经 purego 调用，输出 24kHz WAV）。对外实现 legado 的 HttpTTS 协议，并提供可导入的配置预设生成命令。

设计与决策依据见 [DESIGN.md](DESIGN.md)，版本变更见 [CHANGELOG.md](CHANGELOG.md)。

## 快速开始

### Docker（推荐）

官方镜像 `ghcr.io/everyx/legado-tts` 支持 `linux/amd64` 与 `linux/arm64`，标签包含 `latest`、`x.y.z`、`x.y`、`x`。镜像已内置 mili 原生库与模型，**不需要设置任何 `MILI_*` 环境变量**，系统加载器与默认模型目录会自动启用 mili：

```bash
docker run -d --name legado-tts -p 8080:8080 ghcr.io/everyx/legado-tts:latest
curl -fsS http://127.0.0.1:8080/healthz

# 设置 AUTH_TOKEN 后带鉴权请求
curl -fsS -H 'Authorization: Bearer <TOKEN>' \
  --get --data-urlencode 'text=你好' --data-urlencode 'speed=10' \
  http://127.0.0.1:8080/tts -o out.mp3
```

镜像内以非 root 用户 `65532:65532` 运行，基础环境为 Debian bookworm-slim（purego 需要 glibc/libdl 动态加载，不使用 Alpine/musl 或 distroless）。启用磁盘缓存、鉴权的示例：

```bash
docker run -d --name legado-tts -p 8080:8080 \
  -e AUTH_TOKEN='<TOKEN>' \
  -e CACHE_DIR=/cache -e CACHE_MAX_MB=256 \
  -v legado-tts-cache:/cache \
  ghcr.io/everyx/legado-tts:latest
```

- `/cache` 已预建并归属 `65532`，使用命名卷可直接继承权限；若挂宿主机目录，需先 `chown -R 65532:65532 <dir>`。`CACHE_DIR` 非空才启用缓存，目录对 `65532` 不可写会启动报错。
- 镜像内默认 `WORKDIR /app`，模型位于 `/app/models/mili`，原生库位于 `/usr/local/lib/libmili_ffi.so` 并已执行 `ldconfig`。
- 公网部署请设置 `AUTH_TOKEN` 并使用 HTTPS 反向代理；详见下文「运行行为与安全」。

### 源码构建

需要 Go 1.27+：

```bash
go build -o legado-tts .
./legado-tts --listen-addr :8080
```

源码运行时，若未提供 `libmili_ffi.so` 和模型则只启用 Edge；启用 mili 需要构建 Rust 1.101.0 固定工具链下的原生库并提供模型，步骤见「mili 引擎」。查看版本：

```bash
./legado-tts --version
```

其他子命令：

```bash
# 生成 legado 可导入的交互式预设
./legado-tts preset --help

# 下载并校验 mili 模型
./legado-tts download-mili-models --help
```

## 在 legado 里使用

「我的 → 朗读引擎」中可以手动新建 HttpTTS 引擎，也可以直接用 `preset` 命令生成可导入的预设。

> **voice 统一前缀（破坏性变更）**：所有 `voice` 必须写成 `edge-<Edge音色ID>` 或 `mili-<mili音色名>`，不再接受无前缀的 Edge 音色；`DEFAULT_VOICE`、`/voices` 与 `preset` 默认音色同步使用前缀形式。旧 Legado 引擎配置需要给 Edge 音色补上 `edge-`。

### 方式一：生成并导入预设（推荐）

`legado-tts preset` 生成单个 HttpTTS JSON 预设：在 legado 中长按引擎（当前上游版本点击选中也会）会弹出表单，包含 `音色` 下拉框和 `Token` 输入框：

- `url` 通过 `source.getLoginInfoMap().get('音色')` 读取当前选中的音色；
- `header` 用内联 JS 读取 `Token` 动态生成 `Authorization: Bearer ...`，Token 为空时返回 `{}`；
- `loginUrl` 与 `音色` 下拉的 `action` 会把当前音色同步到 `sourceVariable`；legado 的 TTS 缓存 key 包含 `sourceVariable`，切换音色后不会命中旧音色的缓存。

```bash
# token 建议走环境变量，避免留在 shell 历史
AUTH_TOKEN=... legado-tts preset \
  --base-url https://tts.example.com \
  --voices edge-zh-CN-XiaoxiaoNeural,edge-zh-CN-YunxiNeural,mili-suqing,mili-linxi,mili-luchuan \
  --voice mili-suqing \
  -o legado-preset.json
```

| 参数 | 必填 | 默认值 | 说明 |
|---|---|---|---|
| `--base-url` | 否 | `http://localhost:8080` | 服务根地址；只接受 http/https，末尾 `/` 和 `/tts` 会归一化，不能带查询/片段/逗号/用户名密码 |
| `--voices` | 否 | `edge-zh-CN-XiaoxiaoNeural,edge-zh-CN-YunxiNeural,mili-suqing,mili-linxi,mili-luchuan` | 长按弹窗中 `音色` 下拉的选项（逗号分隔；每项必须带 `edge-`/`mili-` 前缀，基础音色名符合 `^[A-Za-z0-9-]{2,64}$`，自动去重） |
| `--voice` | 否 | `--voices` 第一项 | 默认选中的音色；不在 `--voices` 中会自动补入首位 |
| `--token` | 否 | 环境变量 `AUTH_TOKEN`（没有则为空） | 写入 `Token` 密码框默认值；为空时不预填，可在 legado 弹窗里填写。显式 `--token=` 可覆盖环境变量强制清空 |
| `-o`, `--output` | 否 | 标准输出 | 原子写入文件（同目录临时文件+rename），拒绝符号链接/目录；类 Unix 权限 `0600`，Windows 只支持只读位 |

- `--base-url` 填 legado 实际访问的地址：公网通常用 HTTPS 反代域名（如 `https://tts.example.com`），本机调试用 `http://127.0.0.1:8080`；不要在容器内填 `localhost` 后拿到外部设备导入。
- 生成的 JSON 只包含必要字段：`name`（`legado-tts（长按设置）`）、`url`、`header`、`loginUi`（`音色` select 与 `Token` password）、`loginUrl`。不写 `id`、`contentType`、`concurrentRate`、`pauseDuration` 等选填字段；legado 的 `contentType` 为空时不做正则校验，Media3 按内容嗅探 MP3/WAV。
- `音色` 选项使用完整规范音色 ID：`edge-*` 走 Edge，`mili-*` 走 mili；预设不单独拆分 engine/voice 变量，避免出现 engine 与 voice 不一致的组合。
- 导入入口：「我的 → 朗读引擎 → 右上角菜单 → 本地导入/在线导入」；编辑页右上角「粘贴源」也接受单个 JSON 对象。
- 切换音色后请点弹窗右上角确定保存；若使用 legado 的「清除登录信息」，清除后重新选择音色并确定一次。
- 预设不带 `id`，重新导入会新增同名引擎而不是覆盖旧引擎；建议先在 legado 中删除旧引擎再导入。
- 生成的预设文件可能含 Token：`-o` 在类 Unix 上以 `0600` 创建；如果改用标准输出重定向，请先 `umask 077` 或事后 `chmod 600`。不要把 Token 写进脚本或提交到仓库。

Docker 镜像同样可以生成预设（不传 `-o` 时写标准输出）：

```bash
umask 077
docker run --rm -e AUTH_TOKEN ghcr.io/everyx/legado-tts:latest \
  preset --base-url https://tts.example.com > legado-preset.json
```

### 方式二：手动填写 URL

「我的 → 朗读引擎 → 新建」。把 `HOST:8080` 换成 legado 实际能访问到的地址与端口；经过 HTTPS 反向代理时直接用 `https://你的域名/tts`（不要再带 `:8080`）。

**短文本（GET）**：

```
http://HOST:8080/tts?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}
```

**长文本 / 流式（POST，URL 选项）**：绕过 GET URL 长度限制，`stream=1` 让 Edge 边合成边返回（首字节更早；mili 仍返回完整 WAV）：

```
http://HOST:8080/tts,{"method":"POST","body":{"text":{{JSON.stringify(speakText)}},"speed":{{speakSpeed}},"stream":1}}
```

常用附加参数：

- `voice`：固定音色，必须带引擎前缀：`edge-<Edge音色ID>`（如 `edge-zh-CN-YunxiNeural`）或 `mili-<mili音色名>`（如 `mili-suqing`）。不写时使用 `DEFAULT_VOICE`（默认 `edge-zh-CN-XiaoxiaoNeural`）。无前缀或前缀大小写不对会返回 400；`/voices` 返回的 `shortName` 均为前缀形式。
- `contentType`：留空或 `audio/.*`；留空时 legado 不校验响应头。若手动填写，Edge 用 `audio/mpeg`，mili 用 `audio/wav`，同时支持两者用 `audio/(mpeg|wav)`。
- `header`：服务端设置 `AUTH_TOKEN` 时填 JSON 对象：`{"Authorization":"Bearer <TOKEN>"}`。
- 其他参数：`rate`（如 `+10%`）、`volume`（如 `+0%`）、`pitch`（如 `+0Hz`）、`format`（Edge：`mp3`/`mp3-hq`/`webm`；mili：`wav`）。URL 里百分号要写成 `%25`，例如 `volume=+0%25`。
- `concurrentRate` 保持 `0`；`contentType` 与 `header` 都是可选字段。

### 语速说明

legado 的 `speakSpeed` 范围是 5–50（10 = 1.0x）。服务端映射 `rate = (speed - 10) * 10%`，并把有效范围夹到 `[-50%, +100%]`（即 0.5x–2x，也是微软 Edge 接口实际生效的范围）；legado 滑条调到 2x 以上不会继续加快，也不会报错。

## mili 引擎

mili-tts 是本地推理引擎，作为 Edge 之外的独立引擎接入同一 `/tts` 接口。官方 Docker 镜像开箱即可使用：

| 项目 | 值 |
|---|---|
| 音色 | `mili-suqing`、`mili-linxi`、`mili-luchuan` |
| 输出格式 | 仅 `wav`（24kHz 单声道 PCM16）；显式指定 `mp3`/`mp3-hq`/`webm` 返回 400 |
| 参数限制 | 不支持非零 `volume`/`pitch`（返回 400）；`format` 省略或 `wav` |
| 单次文本上限 | `MILI_MAX_TEXT_RUNES`（默认 2000，实际取它与 `MAX_TEXT_RUNES` 的较小值），超限返回 413 |
| 流式 | `stream=1` 仍返回完整 WAV + 精确 `Content-Length`（不 chunked） |
| 空文本/无可发音内容 | 纯标点或无可发音内容返回 400，不返回静音 WAV |

### 路径与启用规则

- **官方镜像**：原生库 `/usr/local/lib/libmili_ffi.so`（`ldconfig` 收录），模型 `/app/models/mili`，镜像 `WORKDIR /app`，因此默认路径就是 `./models/mili`；不需要设置 `MILI_LIB_PATH` 或 `MILI_MODELS_DIR`。
- **原生库只有两条规则**：
  1. 显式 `MILI_LIB_PATH`（或 `--mili-lib-path`），路径不存在/是目录会报错；
  2. 否则交给系统动态加载器 `dlopen("libmili_ffi.so")`（`LD_LIBRARY_PATH`、`/etc/ld.so.cache` 与系统默认库目录），不做内嵌、不写 `/tmp`/memfd。
  源码启用 mili 的最短流程（Go 1.27+；Rust 版本由 `mili-ffi/rust-toolchain.toml` 固定为 1.101.0）：

  ```bash
  go build -o legado-tts .
  cargo build --locked --release --manifest-path mili-ffi/Cargo.toml
  ./legado-tts download-mili-models          # 默认下载到 ./models/mili
  LD_LIBRARY_PATH=$PWD/mili-ffi/target/release ./legado-tts
  ```

  也可以把 `mili-ffi/target/release/libmili_ffi.so` 安装到系统库路径（如 `/usr/local/lib/` 后 `ldconfig`），或显式设置 `MILI_LIB_PATH`。
- **模型目录只有两条规则**：
  1. 显式 `MILI_MODELS_DIR`（或 `--mili-models-dir`）；
  2. 否则固定 `./models/mili`（相对进程当前目录），没有其他系统目录 fallback。
  模型清单固定为 `trunk.gguf`、`yomi.gguf`、`suqing.film.gguf`、`linxi.film.gguf`、`luchuan.film.gguf`，启动时校验 5 个模型的大小与 SHA256；下载命令还会校验 `LICENSE`/`NOTICE`。
- **`MILI_ENABLED=auto|on|off`**（默认 `auto`）：
  - `auto`：系统库可用且模型校验通过时启用；默认路径下库缺失或模型缺失/校验失败时禁用 mili 并在日志给出 `lib_err`/`models_err`（不阻断 Edge 请求），但 `DEFAULT_VOICE` 为 `mili-*` 时报错；显式指定的路径错误或模型目录校验失败时启动报错。
  - `on`：要求库和模型都可用，否则启动报错。
  - `off`：跳过库/模型探测强制禁用；`DEFAULT_VOICE` 为 `mili-*` 时报错。
- **下载模型**：
  ```bash
  ./legado-tts download-mili-models [--models-dir DIR | -d DIR]
  ```
  目录优先级：`--models-dir`/`-d` > `MILI_MODELS_DIR` > `./models/mili`。下载会校验大小与 SHA256，临时文件校验后原子替换；已存在且校验通过的文件跳过，可重复执行。`scripts/fetch-mili-models.sh` 保留给 Docker 构建使用。官方镜像内模型为只读，容器内执行下载命令需要挂载可写目录或指定 `--models-dir`。
- **缓存与升级**：mili 缓存 namespace 包含模型、词典与 `libmili_ffi.so` 的指纹（`mili:<fingerprint>`）；升级模型或原生库后旧 mili 缓存自动失效，不影响 Edge 缓存。系统库升级后重新 `ldconfig` 或替换文件即可；若无法从 `/proc/self/maps` 定位并哈希系统库会启动报错，不会静默复用旧缓存 namespace。
- **其他 mili 配置**：发音词典、线程数、并发、超时与重试参数见「配置项」表；`MILI_THREADS` 与 `MILI_MAX_CONCURRENCY` 同时调大会按乘积占用 CPU/线程，小主机建议保持默认。

### 从旧版 mili 配置迁移

| 项 | 旧 | 新 |
|---|---|---|
| 原生库 | `/usr/local/lib/mili/libmili_ffi.so`（需 `MILI_LIB_PATH`） | `/usr/local/lib/libmili_ffi.so`（`ldconfig` 收录，系统加载器自动找到） |
| 模型目录 | `/models/mili`（需 `MILI_MODELS_DIR`） | `/app/models/mili`（`WORKDIR /app`，默认 `./models/mili`） |
| 启用方式 | 两个环境变量都设置才启用 | 默认 `MILI_ENABLED=auto` 自动启用/降级，可用 `on`/`off` 控制 |

- 旧 compose/systemd 中写死的 `MILI_LIB_PATH=/usr/local/lib/mili/...` 或 `MILI_MODELS_DIR=/models/mili` 请删除（使用新默认）或改成新路径；旧路径不存在会在显式配置时报错。
- 旧版挂载到 `/models/mili` 的模型卷需改挂到 `/app/models/mili`；否则会使用镜像内置模型或按默认目录缺失降级。

## API

| 接口 | 说明 |
|---|---|
| `GET/POST /tts` | 合成音频；支持 JSON 或表单 POST；参数见下表 |
| `GET /voices` | 音色列表 JSON；`shortName` 均为 `edge-*`/`mili-*` 前缀形式；支持 `locale=zh-CN`、`q=` 过滤；启用 mili 时包含 `mili-*` 静态音色 |
| `GET /healthz` | 健康检查 JSON；返回 `voicesCached`、`inflight`、`queued`、`flights`、`waiters`，`mili` 对象包含 `enabled/ready/inflight/queued/flights/waiters` |

`/tts` 参数：

| 参数 | 默认 | 说明 |
|---|---|---|
| `text` | 必填 | 去首尾空白后不能为空；超 `MAX_TEXT_RUNES`（默认 8000）返回 413；请求体上限 128KiB |
| `voice` | `DEFAULT_VOICE`（默认 `edge-zh-CN-XiaoxiaoNeural`） | 必须带引擎前缀：`edge-<Edge音色ID>` 走 Edge，`mili-<mili音色名>` 走 mili；基础音色名需符合 `^[A-Za-z0-9-]{2,64}$`；无前缀或前缀大小写不对返回 400；音色表可用时校验存在性 |
| `rate` | `+0%` | 如 `+10%`、`-20%`，服务端归一化并夹到 `[-50%, +100%]`；与 `speed` 互斥 |
| `speed` | 无 | legado `speakSpeed`，10 = 1.0x，映射 `rate=(speed-10)*10%` |
| `volume` | `+0%` | Edge 音量；mili 仅接受 0 |
| `pitch` | `+0Hz` | Edge 音调，如 `+10Hz`/`-5%`；mili 仅接受 0 |
| `format` | Edge `mp3`；mili `wav` | Edge：`mp3`（48k）/`mp3-hq`（96k）/`webm`（24k 单声道 Opus）；mili 仅 `wav`；webm 不支持多段长文本 |
| `stream` | `0` | `1`/`true` 开启流式；Edge 未命中缓存时 chunked 逐帧返回，命中缓存返回完整响应；mili 仍返回完整 WAV |

响应约定：

- 成功：`200`，Edge 返回 `audio/mpeg` 或 `audio/webm`，mili 返回 `audio/wav`；完整响应带精确 `Content-Length`（Edge `stream=1` 未命中缓存时除外，为 chunked），并带 `X-Cache: HIT|MISS` 与 `X-Rate`。
- 失败：非 2xx + `text/plain; charset=utf-8` 中文错误文案（legado 会把正文显示到日志/弹窗）。常见状态码：`400` 参数错误/音色不存在/webm 多段，`401` 鉴权失败，`413` 文本或请求体过大，`502` 上游失败，`503` 等并发名额超时或音色列表不可用，`504` 上游/单段合成超时。
- `/tts` 在设置 `AUTH_TOKEN` 时要求请求头 `Authorization: Bearer <TOKEN>`；`/voices` 与 `/healthz` 不校验鉴权。

## 配置项

所有服务配置项都可用同名环境变量或命令行 flag 设置，**flag 优先**（flag 名称为小写连字符形式，例如 `LISTEN_ADDR` 对应 `--listen-addr`）：

| 环境变量 / flag | 默认值 | 说明 |
|---|---|---|
| `LISTEN_ADDR` / `--listen-addr` | `:8080` | 监听地址 |
| `DEFAULT_VOICE` / `--default-voice` | `edge-zh-CN-XiaoxiaoNeural` | 请求未带 `voice` 时的默认音色 |
| `AUTH_TOKEN` / `--auth-token` | 空 | 设置后 `/tts` 要求 `Authorization: Bearer <token>` |
| `PROXY` / `--proxy` | 空 | 访问 Edge 接口的代理 URL |
| `MAX_TEXT_RUNES` / `--max-text-runes` | `8000` | 单次请求文本上限（rune） |
| `MAX_CONCURRENCY` / `--max-concurrency` | `1` | 全局上游并发上限（保守默认，避免触发 Edge 风控） |
| `CHUNK_CONCURRENCY` / `--chunk-concurrency` | `1` | 流式预取 worker 上限；`1` 表示关闭预取 |
| `QUEUE_TIMEOUT` / `--queue-timeout` | `30s` | 等待并发名额超时 |
| `CHUNK_TIMEOUT` / `--chunk-timeout` | `30s` | 单段合成超时 |
| `RETRY_BUDGET` / `--retry-budget` | `45s` | 单请求/flight 失败重试总时间预算 |
| `DIAL_TIMEOUT` / `--dial-timeout` | `20s` | 上游建连超时 |
| `CHUNK_BYTES` / `--chunk-bytes` | `4096` | 每段转义后字节上限 |
| `CHUNK_MAX_RUNES` / `--chunk-max-runes` | `500` | 每段原始 rune 数上限 |
| `VOICE_CACHE_TTL` / `--voice-cache-ttl` | `24h` | 音色表缓存 TTL |
| `CACHE_DIR` / `--cache-dir` | 空 | 磁盘缓存目录；空表示不缓存 |
| `CACHE_MAX_MB` / `--cache-max-mb` | `64` | 磁盘缓存上限 MB（按最后修改时间淘汰最旧文件） |
| `MILI_ENABLED` / `--mili-enabled` | `auto` | mili 启用模式：`auto`/`on`/`off` |
| `MILI_LIB_PATH` / `--mili-lib-path` | 空 | 显式指定 `libmili_ffi.so`；空则走系统加载器 |
| `MILI_MODELS_DIR` / `--mili-models-dir` | 空 | 显式指定 mili 模型目录；空则使用 `./models/mili` |
| `MILI_USER_DICT_ZH` / `--mili-user-dict-zh` | 空 | mili 中文发音词典路径 |
| `MILI_USER_DICT_EN` / `--mili-user-dict-en` | 空 | mili 英文发音词典路径 |
| `MILI_THREADS` / `--mili-threads` | `2` | mili Rust 内部并行线程数（1–64） |
| `MILI_MAX_CONCURRENCY` / `--mili-max-concurrency` | `1` | mili 请求级并发上限 |
| `MILI_TIMEOUT` / `--mili-timeout` | `60s` | mili 单段合成超时 |
| `MILI_MAX_ATTEMPTS` / `--mili-max-attempts` | `1` | mili 单段最大尝试次数（1–8） |
| `MILI_MAX_TEXT_RUNES` / `--mili-max-text-runes` | `2000` | mili 单次请求文本上限（实际取它与 `MAX_TEXT_RUNES` 较小值） |

## 运行行为与安全

- **磁盘缓存**：`CACHE_DIR` 非空才启用；`CACHE_MAX_MB` 只是上限，单独设置它不会开启缓存。Edge 按音色/语速/音量/音调/格式/文本缓存整段音频，mili 额外带指纹 namespace（见上文）。命中响应带 `X-Cache: HIT`；流式请求命中缓存时回退为带精确 `Content-Length` 的完整响应；失败不写缓存；临时文件使用唯一名后原子替换，同 key 并发写不交错。
- **重试与合并**：瞬时上游/连接错误（含超时、429；403 最多重试 1 次）在 `RETRY_BUDGET`（默认 45s）内按指数退避 + jitter 重试；成功尝试不计入预算。默认 `CHUNK_CONCURRENCY=1` 关闭流式预取，最坏失败等待 ≤ `RETRY_BUDGET`；只有开启并行预取（`MAX_CONCURRENCY` 与 `CHUNK_CONCURRENCY` 均 >1）时流式最坏等待才约 ≤ 2 倍预算（默认约 90s，低于 legado 的 300s 读超时；若把 `RETRY_BUDGET` 调到 >140s 则不再保证）。相同 key 的并发请求合并为一次上游合成（single-flight），legado 流式朗读的重复拉取会共享结果。
- **日志**：失败请求/attempt 以结构化 WARN 记录 `req`（key 前 12 位）、`chunk`、`attempt`、`kind`、`msg`、`err`、耗时、字节数等；不记录正文；重试恢复记 INFO。
- **安全与前置条件**：
  - 服务依赖准确的系统时钟（微软 Sec-MS-GEC 校验，偏差过大会导致 Edge 403/握手失败）；主机请启用 NTP。
  - 公网部署请设置 `AUTH_TOKEN` 并使用 HTTPS 反向代理暴露；生成预设文件可能包含 Token，注意文件权限，不要提交到仓库。
  - 默认 `MAX_CONCURRENCY=1`、`CHUNK_CONCURRENCY=1` 是保守值，适合小主机并降低触发 Edge 连接重置的概率；流量较大时再评估调高。

## 开发

```bash
# Go 测试：默认会用 gcc 现场编译 internal/mili/testdata/fake_mili.c 验证 purego ABI，不依赖 Rust 工具链
go test -race ./...

# 无 cgo 路径测试
CGO_ENABLED=0 go test ./internal/mili

# Rust 侧构建与单测（rust-toolchain.toml 固定 1.101.0）
cargo build --locked --release --manifest-path mili-ffi/Cargo.toml
cargo test --locked --release --manifest-path mili-ffi/Cargo.toml

# 真实接口集成测试（按需，需要网络/真实模型）
REAL_EDGE=1 go test ./internal/tts -run RealEdge -v
MILI_REAL_LIB=$PWD/mili-ffi/target/release/libmili_ffi.so \
MILI_TEST_MODELS_DIR=/path/to/models go test ./internal/mili -run RealEngineSmoke -v

```

发版走 Conventional Commits + release-please：合并 release PR 后自动打 tag/生成 CHANGELOG，并由 GitHub Actions 构建多架构镜像推送到 GHCR。CI（`.github/workflows/ci.yml`）覆盖 Rust 构建与模型 smoke、Go 单测/vet、`CGO_ENABLED=0` 测试、真实 `.so` smoke、`download-mili-models`/`preset` 命令 smoke，以及 amd64/arm64 容器正向与负向 smoke。

`go.mod` 通过 `replace` 引用 fork `github.com/everyx/edge-tts-go` 的 `feat/context-timeout` 分支（补丁包括 `StreamContext`、握手状态码、`ListVoicesContext`、`StreamContextTo` 与连接复用 `Session` 等），接入原因与实现细节见 [DESIGN.md](DESIGN.md)。
