# 百炼实时语音识别的接入与对账

## 开通范围

使用已开通语音识别的北京地域阿里百炼按量渠道。保持原有发布渠道和定价不变，先在隔离的测试分组放行模型与个人令牌，验证成功再发布给目标分组。应用只使用网关令牌。百炼密钥留在渠道内，不能写入客户端、命令行参数或日志。

支持的渠道地址为 `https://dashscope.aliyuncs.com` 或 `https://{工作空间ID}.cn-beijing.maas.aliyuncs.com`。上游使用 WSS 和固定的 `/api-ws/v1/inference`。请按[地域与接入地址](https://help.aliyun.com/zh/model-studio/regions)核对渠道与密钥。禁止跨模型映射。

该路由按上游用量结算。请使用按量付费工作空间的密钥，允许新版密钥包含点号。网关在连接前拒绝 [Token Plan 专属地址](https://help.aliyun.com/zh/model-studio/base-url) `token-plan.cn-beijing.maas.aliyuncs.com` 和以 `sk-sp-` 开头的[套餐密钥](https://help.aliyun.com/zh/model-studio/use-chat-client-or-development-tool/)。

## 模型和价格

先确认站点实际计价币种、单位额度与分组倍率。不要将厂商人民币报价直接填入美元字段。下列设置不提供默认价格。

| 模型 | 网关设置 | 计量来源 |
|---|---|---|
| `fun-asr-realtime` | 可视定价器选择按用量的表达式，使用单一正秒价 `tier("base", u("seconds") * 单价)`，将单价替换为每秒价格数值。清除该模型的按次价和旧模型倍率 | [Fun-ASR](https://help.aliyun.com/zh/model-studio/fun-asr-server-events) 句末确认的累计秒数 |
| `qwen-audio-3.1-asr-flash-streaming` | 使用倍率模式，显式设置模型倍率与补全倍率，移除该模型的按次价。输入本身就是音频 token，补全倍率为输出与输入单价比 | [Qwen ASR](https://help.aliyun.com/zh/model-studio/qwen-audio-asr-streaming-server-events) 上游累计输入和输出 token |
| `qwen-audio-3.1-asr-flash-message` | 短语音模型。按该模型原名独立设置模型倍率和补全倍率，移除按次价。Streaming 的定价不会自动生效 | [Qwen ASR Message](https://help.aliyun.com/zh/model-studio/qwen-asr-message-server-events) 上游累计输入和输出 token |

每次任务冻结价格与分组倍率。Fun 的费用按累计秒数乘以秒价、每计价单位的额度和组倍率。Qwen 的额度按输入 token 加上输出 token 乘补全倍率的总和，再乘模型倍率和组倍率。累计量不重复相加。前一秒的预留会随新音频增加，Qwen 每秒按 16 个输入、8 个输出 token 估算预留，最终只按上游实际用量结算。最终额可能超过预留。

当上游已经确认用量，订阅额度却无法补足差额时，网关拒绝成功回执，只将已有预留记入消费日志。管理员可按请求号和 `admin_info.asr_unpaid_quota` 核对未结清额。此时不会自动改扣个人钱包，也不会自动重试录音。

## 目录与路由

定价页和模型列表只展示已配置有效价格的识别模型。阿里渠道在网关定价目录中声明 `bailian-asr-stream`，方法为 GET。客户端的个人算力目录使用模型原名和独立网关基址，`apiFormat`、`endpointPath` 两个对话协议字段均留空（省略或使用 JSON null），语音适配器自行拼接下述路由。不要将聊天接口路径或空字符串填入这两个字段。

## 连接协议

服务端携带 `Authorization: Bearer <网关个人令牌>`，升级 `GET /v1/audio/transcriptions/stream?model=<模型名>`。反向代理须支持双向 WebSocket。保留现有 TokenAuth、限流、分组和渠道筛选。拒绝浏览器 Origin 和子协议传递凭据。每个连接只接受一个任务。

1. 发送原生 `run-task`，模型必须和查询参数一致。使用双工模式，任务组为 audio、任务为 asr、函数为 recognition，格式为 pcm，采样率 16000。
2. 等待 `task-started` 后实时发送单声道 PCM16 小端二进制。每帧至多 64 KiB，任务至多 33 秒、4096 帧。使用同一个任务 ID 发送 `finish-task`。
3. 按句修订 `result-generated` 预览。只在收到 `task-finished` 时确认任务成功。断线和取消后网关会尝试结束上游任务并收取最终用量，客户端不要自动重发整段录音。

两个 Qwen 型号都可设置 `keep_dialect=true` 和近场 `vad_model="near_meeting_16k"`。仅 Message 型号须在 `payload.parameters` 中额外设置 `intermediate_result_enabled=true` 以开启实时预览。该型号只在句子最终结果保留方言表达，准确率对照请使用定稿文本。详见 [Message 客户端事件](https://help.aliyun.com/zh/model-studio/qwen-asr-message-client-events)。

## 发布核对

1. 先以合入提交生成候选镜像，按仓库发布流程核验目标仓库的镜像摘要和签名。记录当前运行镜像的摘要，保留现有渠道、价格与分组配置快照。本功能沿用现有日志和额度表，无需单独迁移。
2. 核对候选提交的三种数据库契约测试结果。通过实际反向代理，从服务端用测试分组检查 WebSocket 返回 101，代理空闲超时应覆盖整次识别和结算。分别检查无模型权限、未定价、开始前断开和正常识别。每次只对一个账户、一个模型、一个入口发起一次识别。
3. 普通会话和沉浸式交互分别用同一段已获授权的录音，保留请求号、首字、更新间隔、末帧到定稿、最后语音帧到自动判停后定稿的时间。分开记录手动停录和连续开麦，不能把静音等待从连续开麦耗时中扣掉。
4. 将下面的结算检查与实际账单逐笔对齐。遇到重复扣款、已确认用量缺少日志、超额未结清、WebSocket 无法升级或原有语音入口回归时停止扩大投放，按下述顺序回退。账单尚未生成时保留待核对项。

## 验收与回退

- 用受限令牌核对拒绝无权限模型、握手后断开全额退款、任务中断按已确认量结算、缺失计量拒绝成功。关闭消费日志时不得启动。
- 用真实录音逐笔核对一条消费日志中的模型、用户、令牌、分组、额度、计费来源、`asr_billing_unit`、秒数或 token。确认钱包扣费与业务账本同步后的累计余数一致。网关标准日志库与钱包不保证跨库事务，日志写入异常须先停用相关入口并核对差异，不能自动重发录音。
- 回退时先从算力目录撤下对应模型，等在途任务结算后撤下测试渠道的模型授权，再按部署流程回退版本。保留历史日志与账本，原有整段语音和通用实时路由无需改动。
