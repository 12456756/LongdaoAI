# 提示词空值占位调整（2026-12-22）

## 最终范围

按最后确认的方案执行：保留现有模型映射、协议转换和其他兼容逻辑。本次只调整平台自动添加、覆盖提示词的行为；并非请求体完全不做任何转换。

统一占位内容：

```text
Follow the instructions and conversation provided by the client.
```

仅在对应上游提示词字段缺失、null、空字符串或纯空白时使用。非空提示词原文保留；类型不合法时保留原值，由原有校验或上游返回错误，不把错误类型悄悄改为占位内容。任何非空提示词都会进入上下文，不能承诺绝对零影响。

## 已覆盖路径

- OpenAI Responses 普通 HTTP：API Key / OAuth、普通请求和 compact。
- OpenAI Responses 自动透传：空值补最小占位后转发，已有内容不追加。
- Chat Completions 转 Responses、Claude Messages 转 Responses：上游需要 instructions 时使用同一占位。
- Responses WebSocket：普通入口、透传入口、首轮与后续 response.create，以及使用 HTTP 桥接的上游请求。
- Claude OAuth：原生 Messages，以及 Chat / Responses 转 Claude 的兼容入口。原有 system 保留在原位置，空值只补同一占位，不再替换成 Claude Code 系统模板或插入模拟的 user / assistant 对话。
- 后台账号的 Responses 连通性测试使用同一占位，不再使用内置 GPT-5 Codex 全文模板。
- Antigravity 的 Claude/Gemini 桥接：不再注入 Antigravity 身份、模型自称、MCP XML 指令或结束标记，也不再过滤客户端 OpenCode 提示词。空值使用统一占位；已有 system 内容保持原文。
- 后台 Gemini 连通性测试与 Responses compact 探测也使用同一占位。渠道健康检查自行构造的算术测试属于独立测试任务，保留其测试指令，不会添加到用户模型调用中。

原生 Chat Completions、Claude API Key 请求中原本不要求额外系统提示词的路径，不为它们新增身份提示词。

## 停止的自动注入

- 按模型名称选择 GPT-5 / GPT-5.1 / GPT-5.2 等完整 Codex 提示词。
- 生图桥接的行为指令、Spark 的模型身份及生图限制说明。
- Messages 兼容路径中的任务列表管理指令。
- 服务端强制 Codex 模板对客户端提示词的覆盖。
- Claude OAuth 的身份前缀、扩充模板，以及对客户端 OpenCode 身份句的替换。
- OAuth system 消息内容不再复制到 instructions；仅保留协议兼容所需的 system → developer 角色适配，原文留在 input。

历史模板文件、兼容配置字段及部分旧辅助函数仍保留，但上述推理转发路径不再调用这些注入函数。客户端自己携带的旧身份说明或对话历史不会被清洗或改写，本次修改也不会修改已保存的历史对话。

## 验证

后端编译通过。最终 6 个包共 **10,569 个通过测试条目（含子测试）**。

补充的 Antigravity 全包验证 **175 项通过**；厂商适配、空值处理及账号探测定向验证 **194 项通过**。这些补充验证与上表部分服务层测试重叠，不重复合计。

| 包 | 通过条目 |
|---|---:|
| internal/pkg/openai | 141 |
| internal/pkg/apicompat | 336 |
| internal/service/openai_ws_v2 | 44 |
| internal/server/routes | 37 |
| internal/handler | 1200 |
| internal/service | 8811 |

扩展回归发现并在最终回归中排除以下 2 个测试，未改动对应模块：

1. `TestContentModerationRuntimeSnapshotRefreshFailureKeepsStaleConfig`：内容审核配置缓存刷新等待超时；扩展与定向运行中均出现。
2. `TestVideoContractHTTPCreateLookupCancelAndOwnership`：SEP 视频查询租约的 UPDATE 不在 SQL mock 预期中；单独重跑仍失败。

本次相关测试覆盖：空值与非空值、保留前后空白、重复处理幂等、无模型身份补入、原消息保留、强制模板不覆盖、任务管理指令不追加，以及 HTTP / WebSocket 多轮转发。

仅使用本地模拟上游，没有真实模型调用，没有生成费用或账号余额变动。尚未进行真实 OAuth 上游兼容性验证，不能把模拟测试结果视为真实上游已验证。

## 生效状态

本次提示词调整独立提交并整合至本地 main；此前缓存计费的未提交改动保留在原工作树，不包含在本次提交中。未重启本地服务，需要重新编译并重启后端才会生效。
