# legado-tts

给开源阅读 App「legado」用的在线朗读 TTS Web 服务：Go 单二进制，后端是微软 Edge 朗读接口（通过 [edge-tts-go](https://github.com/wujunwei928/edge-tts-go) 的 [fork](https://github.com/everyx/edge-tts-go)）。设计与决策依据见 [DESIGN.md](DESIGN.md)。

## 在 legado 里配置

「我的 → 朗读引擎 → 新建」：

**推荐（GET）**，URL 填：

```
http://HOST:8080/tts?text={{encodeURIComponent(speakText)}}&speed={{speakSpeed}}
```

需要固定音色/音量/音调时加参数：`&voice=zh-CN-YunxiNeural&volume=+0%25&pitch=+0Hz`（`%` 在 URL 里要写成 `%25`）。
`contentType` 留空或填 `audio/.*`；`concurrentRate` 保持 `0`。

**长文本（POST，URL 选项）**，绕过 GET URL 长度限制，加 `"stream":1` 边合成边播放（首字节更早，无需等整段合成完）：

```
http://HOST:8080/tts,{"method":"POST","body":{"text":{{JSON.stringify(speakText)}},"speed":{{speakSpeed}},"stream":1}}
```

**鉴权**：服务端设了 `AUTH_TOKEN` 时，引擎的 `header` 填 JSON 对象：

```
{"Authorization":"Bearer <AUTH_TOKEN>"}
```

### 语速说明

legado 的 `speakSpeed` 范围 5–50（10 = 1.0x）。服务端映射 `rate = (speed-10)*10%`，但微软接口实际只生效 **0.5x–2x**（0.5x 以下、2x 以上被截断），所以 legado 滑条调到 2x 以上效果不变，不会报错。

## 接口

| 接口 | 说明 |
|---|---|
| `GET/POST /tts` | 合成音频。参数：`text`（必填）、`voice`、`rate`（如 `+10%`）、`speed`（legado 倍速，10=1.0x，与 `rate` 互斥）、`volume`、`pitch`（如 `+10Hz`/`-5%`）、`format`（`mp3` 默认 / `mp3-hq` / `webm`）、`stream`（`1`/`true` 边合成边返回 chunked 流，默认整段返回）。POST 支持 JSON 或表单 |
| `GET /voices` | 音色列表（JSON，可加 `locale=zh-CN`、`q=` 过滤） |
| `GET /healthz` | 健康检查 |

成功响应：`200`，`Content-Type: audio/mpeg`（或 `audio/webm`），精确 `Content-Length`；失败响应：非 2xx + `text/plain; charset=utf-8` 的中文提示（legado 会把正文显示到日志/弹窗）。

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

镜像以 distroless `nonroot` 用户运行（uid/gid 均为 `65532`），启用缓存时该目录必须对 65532 可写，否则服务启动即报错退出。镜像已预建 `/cache` 并归属 65532，可直接挂卷：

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

配置项均可用同名环境变量（`flag` 优先）：`LISTEN_ADDR`、`DEFAULT_VOICE`、`PROXY`、`MAX_TEXT_RUNES`(8000)、`CHUNK_BYTES`(4096)、`CHUNK_MAX_RUNES`(500)、`MAX_CONCURRENCY`(4)、`CHUNK_CONCURRENCY`(2)、`QUEUE_TIMEOUT`(30s)、`CHUNK_TIMEOUT`(30s)、`RETRY_BUDGET`(45s)、`DIAL_TIMEOUT`(20s)、`VOICE_CACHE_TTL`(24h)、`CACHE_DIR`（空=不缓存）、`CACHE_MAX_MB`(64)、`AUTH_TOKEN`。

### 重试、合并与日志

- **请求级重试预算 `RETRY_BUDGET`（默认 45s）**：瞬时上游/连接错误（含超时、429；403 最多重试 1 次）在预算内按指数退避 + ±20% jitter 重试，只计失败尝试耗时与退避、成功不计入；每次尝试超时同时受 `CHUNK_TIMEOUT` 与剩余预算约束。最坏失败等待：顺序路径 ≤ `RETRY_BUDGET`，流式并行预取 ≤ 2×`RETRY_BUDGET`（默认约 90s，仍低于 legado 300s 读超时；若 `RETRY_BUDGET` 调到 >140s 则不再保证）。因预算耗尽新段首次尝试也可能被截断，属硬上界取舍。
- **同请求 single-flight**：相同 key 的并发请求（legado 段落流式朗读常见重复拉取）合并为一次上游合成，流式等待者边到边写；首个创建者决定流式/非流式执行方式。正常合并共享响应 `X-Cache: MISS`；flight 创建时二次缓存确认命中则返回完整 `X-Cache: HIT`（带 `Content-Length`）响应。共享流式请求会保留整段音频缓冲（最多 `max(2, MAX_CONCURRENCY)` 个 flight，超出回退直写，不新增内存上限）。
- **日志**：失败请求/attempt 以 WARN 结构化记录 `req`（key 前 12 位）、`chunk`、`attempt`、`kind`、`msg`、`err`（底层错误，单行截断 ≤400 rune）、`elapsed_ms`、`retry_in_ms`、`runes`、`stream`、`format`、`voice`、`rate`、`bytes`；不记录正文；重试恢复记 INFO。

运行前提：主机时钟用 NTP 同步（微软 Sec-MS-GEC 校验依赖时钟）；若放在公网请设 `AUTH_TOKEN` 并建议反代 HTTPS。

## 开发

```bash
go test -race ./...
REAL_EDGE=1 go test ./internal/tts -run RealEdge -v   # 真实调用 Edge 接口的集成测试
```

发版走 Conventional Commits + release-please：合并 release PR 后自动打 tag/生成 CHANGELOG，并由 GitHub Actions 构建多架构镜像推送到 GHCR。CI（`.github/workflows/ci.yml`）在 push 与 PR 上跑 `go vet`、`go test -race`、`go build`。

依赖的 edge-tts-go 补丁在 fork `github.com/everyx/edge-tts-go` 的 `feat/context-timeout` 分支（`go.mod` 通过 `replace` 指向该提交），补丁说明见下：

- `StreamContext(ctx)`：context 取消/超时即关闭连接并回收 goroutine（原 `Stream()` 保留）。
- 握手失败保留 HTTP 响应，校正时钟并返回带状态码的 `HandshakeError`。
- `GetUnixTimestamp` 读时钟偏移加锁，修数据竞争。
- `ListVoicesContext(ctx, proxy)`。
- `StreamContextTo(ctx, w io.Writer)`：把音频帧按到达顺序写入 `w`，供服务端边合成边返回（`stream=1`）。
- `Session`：可复用的 WebSocket 连接，同一条连接顺序发起多次合成，服务端用它做连接池，省掉每次请求的握手延迟。
