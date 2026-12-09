# SEP 查账接口交接

SEP 继续调用 Longdao 的 `GET /api/v1/sep/executions/{execution_id}/billing`。用原执行编号查询，沿用现有服务签名。能读取执行记录时返回 HTTP 200；记录不存在、认证失败或存储不可用时仍返回相应 HTTP 错误。

| 字段 | SEP 处理方式 |
| --- | --- |
| `fee_status` | `pending`：费用未出；`reconciling`：需要核对；`final`：费用已确定。 |
| `gross_cny` | 未出最终账单时为 `null`。最终账单返回人民币金额字符串，例如 `"0.000000"` 或 `"0.858000"`。 |
| `next_poll_after_ms` | 未出最终账单时返回正整数，默认 5000。视频上游要求等待更久时，返回剩余等待时间与默认时间中的较大值。等待后仍需重新查询。最终账单省略此字段。 |
| `billing_error` | 当前核对或结算遇到的原因；没有记录原因时为空字符串。最终金额已确认但结算失败时，该字段也可能有值。 |
| `settlement_status` | `unsettled`：还没有结算回执；`committed`：已结算。费用已确定和结算完成是两件事。 |

查账直接返回本地账单。对话用量来自原请求；缺少可信 Token 用量时，费用保持待核对。视频有任务 ID 且需要确认费用时，可能触发一次后台状态刷新。SEP 查账和视频状态查询共用刷新控制。视频查询处于等待窗口时返回最近确认的状态及 `next_poll_after_ms`，同时给出 `Retry-After`；尚无可信状态时，`status` 和 `is_final` 为 `null`。

结算沿用原接口。重复提交同一编号和内容返回原结果，编号与原请求内容冲突时返回 HTTP 409。余额不足时保留原结算单，补足后继续结算原单。

运维可通过管理员接口 `GET /api/v1/admin/sep/billing-backlog` 查询本集成的积压数量和最老记录年龄，分别返回 `fee_unconfirmed`、`settlement_pending` 和其中的 `insufficient_funds`。上线须先应用迁移 `198_sep_billing_poll.sql`。
