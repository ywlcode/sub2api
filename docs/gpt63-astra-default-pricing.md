# GPT-6.3 Astra 默认价卡

2026-12-11 核对 [模型文档](https://developers.openai.com/api/docs/models/gpt-6.3-astra) 与 [官方定价页](https://developers.openai.com/api/docs/pricing)。目前只登记已公布的 `gpt-6.3-astra`，不推定 6.3 Sol、Pro 或其他型号的价格。

价格单位为 USD / 1,000,000 tokens，未应用用户、分组或渠道倍率：

| 项目 | Standard：输入上下文 ≤272,000 | Standard：输入上下文 >272,000 |
| --- | ---: | ---: |
| 普通输入 | 8 | 16 |
| 缓存读取 | 0.40 | 0.80 |
| 缓存写入 30 分钟 | 10 | 20 |
| 缓存写入 12 小时 | 20 | 40 |
| 输出 | 40 | 60 |

长上下文档位按普通输入、缓存读取与缓存写入的总量判断，严格超过 272,000 后对整次请求生效；沿用账号/分组长上下文开关和显式区间价格的优先级。Fast（`priority` / `fast`）沿用同档位 Standard ×2。GPT-6.3 Astra 不支持 Ultrafast。上表是 API Key 的默认价卡；OAuth 类订阅凭据最终发往 6.3 Astra 时，免除模型自带的长上下文附加费。该判断看实际发送模型，不能由客户端别名或响应中的模型名触发。分组、渠道显式价格仍按原优先级结算。

打包目录与内置兜底均包含价卡；远程目录缺项时仍能使用本地默认价。显式目录条目、别名条目及渠道定价继续优先，包括显式零缓存写价。计费识别兼容 provider 前缀、已知推理强度、日期和 compact 后缀；价卡本身不授予模型权限。

官方另列 Batch 为 Standard ×0.5，符合条件的 Background 2 小时/8 小时完成窗口分别为 ×0.7/×0.6。现有同步计费路径不提供 Batch 接入或按 Background 完成窗口结算的能力，也不把现有 `flex` 档位当成这两种协议已获支持的证据。

没有数据库迁移或历史账单重算。源码合并不表示生产配置已经更新；部署后才生效，回退至本次移植前的 `e4c5f7417` 仍有 6.3 兜底价卡，但不再处理该订阅豁免和 Persistent 策略。

回归用例位于 `backend/internal/service/openai_gpt63_pricing_test.go`，覆盖内置/空远端/旧远端/打包目录、统一 resolver 与旧计费入口、272K 边界、混合缓存 TTL、Fast、显式覆盖和未公布型号隔离。运行结果以对应 PR 当前 head 的 CI 为准。

## Persistent 和 Codex 客户端

- 本地生成的 Codex 目录提供 `low`、`medium`、`high`、`xhigh`、`max`、`ultra`、`persistent` 七个预设。默认 `low`，目录默认/最大上下文为 272,000 / 872,000；它们是客户端元数据，不修改 API 价卡的输入上限。中转已有的自定义模板和明确的能力字段优先。
- 客户端预设与原始 API 参数不同。普通固定 `reasoning.effort` 只用前五档。Responses 可携带 `reasoning.experimental.persistent` 对象（保留 `deadline`），兼容已有布尔标记和 Codex `reasoning.effort: "disabled"`。原始 `effort: "persistent"`、`"ultra"`、`"none"`、`"minimal"` 不是有效固定档。使用支持 Responses 的上游；不能保留持久推理语义的 Chat 回退返回明确错误。
- 未设置强度上限时保留持久推理参数、时钟工具和消息。Key 固定档位优先，再按分组上限执行拒绝或降级。Persistent 高于固定档位；上限为 `ultra` 时降到 `max`，为 `minimal` 时没有可降级的有效档位。会话更新只处理最后生效的推理设置，保留之前的历史。路由解析出最终模型后再次检查上限，不重复做档位映射。
- 使用已有的请求/实际推理档位和出站模型字段。Persistent 没有独立计费倍率，首个可见输出沿用高强度超时。请求中的截止时间不会延长客户端、反向代理、站间转发或上游的超时，也不提供断开后的后台任务托管。

没有 SQL、Ent、账号 JSON、后台设置或主从配置/事件契约新增字段。升级期间旧从站本地处理的请求仍按旧规则执行；需要全站一致执行新策略时，等待主从都升级后再开放相应的本地账号。历史账单不重算。
