# Changelog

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
