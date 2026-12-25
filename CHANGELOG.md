# Changelog

## [0.4.0](https://github.com/everyx/legado-tts/compare/v0.3.0...v0.4.0) (2026-12-25)


### Features

* **httpapi:** 结构化错误日志与 Kind 字符串 ([5d15305](https://github.com/everyx/legado-tts/commit/5d153053443cad5fc9f47c2977b3929425bf0035))
* **tts:** 同请求 single-flight 合并 ([70442a9](https://github.com/everyx/legado-tts/commit/70442a9e3e373c5e721f273324fdfe66cd360215))
* **tts:** 请求级重试预算与统一重试策略 ([1920309](https://github.com/everyx/legado-tts/commit/1920309b18a3f79fa7bf472f8515f4dacf89e617))

## [0.3.0](https://github.com/everyx/legado-tts/compare/v0.2.0...v0.3.0) (2026-12-25)


### Features

* **httpapi:** 流式中断记录错误日志 ([1ce7b27](https://github.com/everyx/legado-tts/commit/1ce7b276f60bdcb559d23d3af0d9481a4c89f77f))
* **tts:** 复用 Edge WebSocket 连接降低首字节延迟 ([bd5b8a3](https://github.com/everyx/legado-tts/commit/bd5b8a376380caf8c8ace01869eeec4e88d0b054))
* **tts:** 流式多段预取 ([6c9253b](https://github.com/everyx/legado-tts/commit/6c9253b28bd2bc3516b132baef6928809655f028))
* 新增 CHUNK_CONCURRENCY 配置并默认切段 500 字 ([c60eaa4](https://github.com/everyx/legado-tts/commit/c60eaa4a9efd71f37a43058c3c5291a4cd52b9d4))


### Bug Fixes

* **tts:** 缓存命中刷新 mtime 实现真 LRU ([a93489b](https://github.com/everyx/legado-tts/commit/a93489ba6bea77dbcb7b95670bc66f0979a1068b))

## [0.2.0](https://github.com/everyx/legado-tts/compare/v0.1.0...v0.2.0) (2026-12-24)


### Features

* **httpapi:** 支持 stream=1 的 chunked 流式响应 ([9e95b63](https://github.com/everyx/legado-tts/commit/9e95b630e9a5a98bc920d407114c333488161d54))
* **tts:** 支持边合成边输出的流式合成 ([2c39b21](https://github.com/everyx/legado-tts/commit/2c39b215b3e5a228346940c2ad9f0b4996b6f816))

## 0.1.0 (2026-12-24)


### Features

* **httpapi:** 实现 legado 兼容的 /tts 与 /voices 接口 ([10b15e2](https://github.com/everyx/legado-tts/commit/10b15e2ecc2ccf5dc35694c8bdc71c5d667fa4e5))
* **tts:** 实现参数归一化、切段转义与合成流水线 ([4560912](https://github.com/everyx/legado-tts/commit/45609128867b5a494a8d04da6b647cac2ea4e80b))
* **voices:** 实现音色表缓存与刷新 ([b7fd263](https://github.com/everyx/legado-tts/commit/b7fd2637bb3f108302ec840562d36fed48904a75))
* 组装配置解析、服务启动与优雅关闭 ([94e4088](https://github.com/everyx/legado-tts/commit/94e4088a4df99c95026b96f9a3e7456ba3935dcf))
