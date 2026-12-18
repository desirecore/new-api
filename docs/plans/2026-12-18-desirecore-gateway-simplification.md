# DesireCore New API 升级与精简计划

2026-12-18 · rc.52 已上线。精简范围为讨论稿，第一批等待产品确认，尚未开发。下列版本号用于安排批次，正式发版时再确定。

## 第一步　升级网关并统一发布基线

- 2026-12-17 生产从 rc.45 升级至 [v1.0.0-rc.52-desirecore.1](https://github.com/desirecore/new-api/releases/tag/v1.0.0-rc.52-desirecore.1)（`076a38fe8`），保留分组模型链路图与权限。两个入口已恢复，Server 的模型和定价接口各返回 43 项。首次同步的 29 条消费中，已逐笔核对 6 条个人消费，含 3 条流式请求。详见[升级说明](../releases/v1.0.0-rc.52-desirecore.1.md)与[生产验收记录](https://github.com/desirecore/server-ops/commit/86ba63beacc67bb69ae9dfab73bc93c03ecd64c8)。
- 产品主线整合上述发布提交和[自建仓库发布流程](https://github.com/desirecore/new-api/commit/3790971635aa8bcb16d994499dfceec782e8506f)。后续从 `desirecore/main` 创建功能分支。按[发布约定](../fork-maintenance.md#product-release-policy)向 GHCR 和自建仓库直推双架构镜像。新版本从 `images.rimian.index` 读取自建仓库摘要，历史版本沿用各自的发布记录。
- 下次发版前核实发布仓库可用的 `RIMIAN_REGISTRY_USERNAME`、`RIMIAN_REGISTRY_PASSWORD` 和镜像及签名读写权限。真实图片、视频、任务失败退款仍需专项验收，执行路径裁剪前须完成。

## 第二步　精简为内部网关与运维控制台

DesireCore 客户端承载用户对话和生成体验，Server 负责用户、团队、订单、收款与商业账本，Admin 负责业务运营。New API 负责渠道路由、执行凭据、实时额度、用量结算、任务与运维。按以下批次独立验证和发布。

### 第一批　控制台与公开入口（候选 .2）

| 模块 | 建议处理 | 验收重点 |
| --- | --- | --- |
| 排行榜 | 显式关闭 `HeaderNavModules.rankings`。12 月 17 日线上缺少该配置时，匿名周榜请求成功 | 页面和快捷入口消失，匿名及登录用户访问 `/api/rankings` 均被拒绝，运维统计可用 |
| 签到、自助注册、邀请推广 | 维持签到和注册关闭，移出推广入口 | 存量账号可登录，Server 可开户，历史返佣余额可查 |
| 内置聊天、Playground | 收起聊天预设，建议仅保留管理员调试 | 分别验证页面和 `/pg/chat/completions` 的访问权限，客户端 `/v1/chat/completions` 正常 |
| 模型广场 | 单独控制页面可见性。保留 `pricing.enabled=true` 和 `requireAuth=true` | 普通用户仍能通过 `/api/pricing` 获取所属分组的模型与价格。直接禁用 pricing 会触发 [Root 校验](../../middleware/header_nav.go#L104) |
| 社区插件市场、Electron | 收起市场入口，保留已用插件的运维和更新路径。现有 Electron 工作流已排除产品标签 | 任务执行及请求处理正常，产品发版仅走网关交付流程 |

拟将导航归为运行概览、模型与渠道、账户与额度、日志与任务、网关治理、系统管理。保留 New API 与 QuantumNous 的项目标识和署名。覆盖桌面与移动导航、首页、概览快捷按钮、个人菜单、旧书签、直接访问和已有用户偏好。页面可见性和服务端授权分别验收。

**开发前待确认**

1. 普通用户是否还需要登录网关查看个人 Key、消费和任务记录？管理员与普通用户各自的默认首页是什么？
2. 模型广场是否保留给运维人员？Playground 开放给哪些管理员角色？
3. 首批是否调整整体导航分组？是否同时收起钱包购买入口、推广入口和社区市场？历史订单与返佣从哪里查询？
4. 哪些精简设置同时用于官方云和私有交付？哪些允许按部署单独开启？

### 第二批　网关自营交易（候选 .3）

先盘点易支付、Stripe、Creem、Waffo 等支付渠道的未完成订单、回调和退款，再核对未核销兑换码、未结返佣及余额。按渠道停止新增充值、自购订阅和发码。存量交易仍可完成、退款、查询和对账，待清零并核实调用方后再退对应接口与 SDK。

保留后台套餐管理、支付合规确认、订阅实例与扣费偏好。12 月 10 日团队算力包上线后曾因订阅权限不足导致付款后交付中断。保留 Server 服务账号的 `billing:read`、`billing:write` 及审计依赖。参见[团队套餐交付](https://github.com/desirecore/desirecore-server/blob/916960c2714730005226a010cb1fa7dfbee49637/apps/cloud-api/src/newapi/team-pack-subscriptions.ts)和[团队退款](https://github.com/desirecore/desirecore-server/blob/916960c2714730005226a010cb1fa7dfbee49637/apps/cloud-api/src/newapi/team-refunds.ts)。

### 第三批　按使用证据删除独立实现（候选 .4）

分别核对官方云和私有部署的 io.net 实例与自动化、第三方登录绑定、插件来源、Midjourney、Suno 和其他低频渠道。每项记录统计时段、路由访问、启用配置、在途任务、历史下载及恢复方式。确认无依赖后再逐个删除，证据不足的模块保留。

## 每批发布与回退

| 场景 | 必须通过的检查 |
| --- | --- |
| 个人账户 | Server 开户、一次性验证、scoped PAT、发 Key、停权、分组模型目录、钱包扣费和用量同步 |
| 团队算力 | 成员 Key、套餐创建与停用、查询与绑定、订阅优先扣费、重试无重复交付、退款失效和操作审计 |
| 私有交付 | `subscription_only` 设置与读回、套餐分组、实际可用模型及额度策略 |
| 网关运维 | 管理员登录与安全验证、分组链路图、定价覆盖、请求过滤、流式与向量请求、媒体查询下载、结算和退款日志 |

每批在隔离环境保存变更前配置和镜像摘要，复测受影响的客户端、Server 和控制台。首批保留表结构及历史数据。若出现定价目录缺失、权限异常、成员 Key 不可用、付款后交付卡住或账务差异，暂停放量，恢复该批配置或上一个已验证镜像。核对切换期间新增订单、订阅、额度、任务和用量游标后再恢复写入。
