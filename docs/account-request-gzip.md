# 账号级请求体压缩

管理后台新建或编辑 API Key 账号时，可设置「请求体压缩」。配置保存在 `accounts.extra`，沿用已有开关，新增可选的 `request_gzip_only` 布尔值。

| 模式 | request_gzip_enabled | request_gzip_only | 符合条件的请求 |
| --- | --- | --- | --- |
| 关闭（默认） | false 或缺失 | 任意 | 原样发送 |
| 仅 gzip | true | true | 包括大于 512 KiB 的请求，一律使用 gzip |
| 自动 | true | false 或缺失 | 1–512 KiB（含）用 gzip，更大时用 zstd |

自动模式适用于同时支持两种请求编码的上游。原先已开启压缩的账号默认使用自动模式。

## 发送行为

- 仅处理至少 1 KiB 的 POST / PUT / PATCH JSON 请求，压缩后更小时才发送压缩正文。
- 发送时按实际编码设置 `Content-Encoding` 和压缩后的 `Content-Length`，保留 `GetBody` 供原有重试使用。
- 小请求、压缩无收益的请求、已有内容编码的请求、WebSocket、multipart 文件上传、未知长度或不可重放的请求体保持原样。
- OAuth、Bedrock 和 Service Account 账号不启用此选项。
- 压缩期间响应请求取消；压缩错误不会开始网络发送。正常的请求超时和流式响应处理仍由原有转发逻辑负责。
- 不额外增加「压缩失败后改发未压缩请求」的重试。上游拒绝某种编码时，按原有账号重试和错误处理规则执行。

API 创建、更新、部分更新和批量更新账号时，可通过 `extra` 设置。下例选择「仅 gzip」。

```json
{
  "extra": {
    "request_gzip_enabled": true,
    "request_gzip_only": true
  }
}
```

部分更新时，将 `request_gzip_only` 设为 `false` 可从「仅 gzip」切回「自动」。将 `request_gzip_enabled` 设为 `false` 可关闭压缩。

## 实现边界

压缩在账号选定之后、HTTP 传输之前执行，使用独立的 `upstream_request_gzip.go` 装饰器，经公共 `gatewayHTTPUpstream` 入口接入；账号测试请求也使用同一压缩逻辑。调度缓存保留两个字段，避免选出账号后丢失配置。

原始请求体不被改写，重试、切换账号、请求哈希和计费仍使用原有数据。压缩收益取决于实际内容，不能用重复文本的压缩率推算所有 20 MB 请求的带宽收益。

OpenAI 自动时区会在确定实际代理出口后再次改写请求；该路径读取保留的原始 JSON，完成改写后重新压缩，保证请求头和请求体中的时区一致。
