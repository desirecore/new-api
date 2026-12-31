# DesireCore New API 升级与精简计划

2026-12-31 · 第一批按方案 A 纳入 [rc.52-desirecore.9](../releases/v1.0.0-rc.52-desirecore.9.md)。实际部署进度以运维记录为准。后两批为候选范围，版本待定。

## 第一步　升级网关并统一发布基线

- 2026-12-17 生产从 rc.45 升级至 [v1.0.0-rc.52-desirecore.1](https://github.com/desirecore/new-api/releases/tag/v1.0.0-rc.52-desirecore.1)（`076a38fe8`），保留分组模型链路图与权限。两个入口已恢复，Server 的模型和定价接口各返回 43 项。首次同步的 29 条消费中，已逐笔核对 6 条个人消费，含 3 条流式请求。详见[升级说明](../releases/v1.0.0-rc.52-desirecore.1.md)与[生产验收记录](https://github.com/desirecore/server-ops/commit/86ba63beacc67bb69ae9dfab73bc93c03ecd64c8)。
- [基线 PR #4](https://github.com/desirecore/new-api/pull/4) 整合上述发布提交和[自建仓库发布流程](https://github.com/desirecore/new-api/commit/3790971635aa8bcb16d994499dfceec782e8506f)。首批功能分支 `feature/desirecore-console-lite` 基于该 PR 的 `72e32831e`，合入前需核对基线审查和合并状态。按[发布约定](../fork-maintenance.md#product-release-policy)向 GHCR 和自建仓库直推双架构镜像。新版本从 `images.rimian.index` 读取自建仓库摘要，历史版本沿用各自的发布记录。
- 下次发版前核实发布仓库可用的 `RIMIAN_REGISTRY_USERNAME`、`RIMIAN_REGISTRY_PASSWORD` 和镜像及签名读写权限。真实图片、视频、任务失败退款仍需专项验收，执行路径裁剪前须完成。

## 第二步　精简为内部网关与运维控制台

DesireCore 客户端承载用户对话和生成体验，Server 负责用户、团队、订单、收款与商业账本，Admin 负责业务运营。New API 负责渠道路由、执行凭据、实时额度、用量结算、任务与运维。按以下批次独立验证和发布。

### 第一批　控制台与公开入口（.9）

| 模块 | 处理方式 | 验收重点 |
| --- | --- | --- |
| 排行榜 | 精简模式强制关闭排行榜，保留原导航配置。12 月 17 日线上缺少该配置时，匿名周榜请求成功 | 页面和快捷入口消失，匿名及登录用户访问 `/api/rankings` 均被拒绝，运维统计可用 |
| 签到、自助注册、邀请推广 | 维持签到和注册关闭，移出推广入口 | 存量账号可登录，Server 可开户，历史返佣余额可查 |
| 内置聊天、Playground | 收起聊天预设，仅管理员可调试 | 分别验证页面和 `/pg/chat/completions` 的访问权限，客户端 `/v1/chat/completions` 正常 |
| 模型广场 | 单独控制页面可见性。保留 `pricing.enabled=true` 和 `requireAuth=true` | 普通用户仍能通过 `/api/pricing` 获取所属分组的模型与价格。直接禁用 pricing 会触发 [Root 校验](../../middleware/header_nav.go#L104) |
| 社区插件市场、Electron | 收起市场入口，保留已用插件的运维和更新路径。现有 Electron 工作流已排除产品标签 | 任务执行及请求处理正常，产品发版仅走网关交付流程 |

#### 首批实现与回退

- 版本号含 `-desirecore.` 时默认启用精简模式。其他构建按需设置 `DESIRECORE_CONSOLE=true`。显式设置为 `false` 后重启网关并刷新浏览器即可恢复原配置。回退前复查旧配置是否开放注册、签到、排行榜和匿名价格访问。切换不会覆盖持久化配置，也不会撤销运维人员保存的价格。
- 保留原导航分组和默认首页、个人 Key、日志、钱包历史与存量返佣转入。保留 New API 与 QuantumNous 标识。复用原表格、选择器、状态徽标和价格抽屉，保持原有计费、渠道路由和数据库结构。销售入口与团队订阅留到第二批分别处理。
- 模型管理默认列出绑定渠道的模型，包含已停用渠道，支持筛选仅元数据、无可用渠道及所有模型。Root 可筛选未定价的具体模型并直接改价。列表和搜索增加可选参数 `channel_state`，先筛选再分页，省略时保留原语义。未绑定的手工记录仍可在「仅元数据」与「所有模型」中找到。
- 定价页默认展示已启用渠道的模型，优先显示缺价和异常，保留「全部价格与预设」及未保存的修改。渠道选模优先显示已选项、主动拉取的上游结果、本站启用模型，之后仍可搜索预设或手工输入。
- `/api/pricing` 继续按登录用户分组返回数据，精简模式强制鉴权。若旧配置已将 `pricing.enabled` 设为 `false`，仍沿用 Root 限制。部署前检查该值及 Server 的实际服务账号权限。

#### 本机验收范围

- 本地生产构建、独立 SQLite 实例、Chromium 桌面与 390 像素移动视口。覆盖空实例、渠道停用、筛选与翻页、预设切换、价格保存及读回、渠道拉取和手动输入、中文布局、历史返佣、直接访问和关闭精简模式。使用本地模拟上游核对 Key、模型清单、对话和按次扣费。真实 Server、支付与团队套餐联调仍按下方发布检查执行。
- `GOWORK=off go test ./... -count=1`、前端 `bun run test --maxWorkers=6`（246 个文件、2,955 项）、`bun run typecheck`、`bun run build` 及变更文件的 oxlint、oxfmt 检查通过。
- 并行运行测试期间，普通用户访问 Playground 接口有一次返回 503，未保留错误正文，原因未确认。单独复测时匿名返回 401、普通用户返回 403，有额度的管理员和 Root 均返回 200，普通用户没有消费记录。按次价格 0.035 和 0.049 美元分别扣减 17,500 和 24,500 额度。发布前在测试环境观察负载和 503 日志。
- 用 `GOWORK=off go test ./controller -run 'TestModelManagementDatabaseMatrix|TestModelScopeRejects' -count=1 -v` 验证 SQLite 3.50.4、MySQL 8.0.46 和 PostgreSQL 16.16，后两者分别设置隔离库的 `TEST_MYSQL_DSN` 和 `TEST_POSTGRES_DSN`。三库均通过，无迁移。
- 权限检查参考 [OWASP ASVS 5.0.0](https://owasp.org/www-project-application-security-verification-standard/)、[认证](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html)、[会话](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)、[授权](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html)及 [OAuth](https://cheatsheetseries.owasp.org/cheatsheets/OAuth2_Cheat_Sheet.html) 指南。服务端复核权限，旧注册配置不能绕过精简模式。验证匿名、普通用户、管理员与 Root 的入口差异，测试 OAuth 拒绝新开户时不写用户、不签发会话。未实连第三方身份服务，未进行完整合规评估。

### 第二批　网关自营交易

先盘点易支付、Stripe、Creem、Waffo 等支付渠道的未完成订单、回调和退款，再核对未核销兑换码、未结返佣及余额。按渠道停止新增充值、自购订阅和发码。存量交易仍可完成、退款、查询和对账，待清零并核实调用方后再退对应接口与 SDK。

保留后台套餐管理、支付合规确认、订阅实例与扣费偏好。12 月 10 日团队算力包上线后曾因订阅权限不足导致付款后交付中断。保留 Server 服务账号的 `billing:read`、`billing:write` 及审计依赖。参见[团队套餐交付](https://github.com/desirecore/desirecore-server/blob/916960c2714730005226a010cb1fa7dfbee49637/apps/cloud-api/src/newapi/team-pack-subscriptions.ts)和[团队退款](https://github.com/desirecore/desirecore-server/blob/916960c2714730005226a010cb1fa7dfbee49637/apps/cloud-api/src/newapi/team-refunds.ts)。

### 第三批　按使用证据删除独立实现

分别核对官方云和私有部署的 io.net 实例与自动化、第三方登录绑定、插件来源、Midjourney、Suno 和其他低频渠道。每项记录统计时段、路由访问、启用配置、在途任务、历史下载及恢复方式。确认无依赖后再逐个删除，证据不足的模块保留。

## 每批发布与回退

| 场景 | 必须通过的检查 |
| --- | --- |
| 个人账户 | Server 开户、一次性验证、scoped PAT、发 Key、停权、分组模型目录、钱包扣费和用量同步 |
| 团队算力 | 成员 Key、套餐创建与停用、查询与绑定、订阅优先扣费、重试无重复交付、退款失效和操作审计 |
| 私有交付 | `subscription_only` 设置与读回、套餐分组、实际可用模型及额度策略 |
| 网关运维 | 管理员登录与安全验证、分组链路图、定价覆盖、请求过滤、流式与向量请求、媒体查询下载、结算和退款日志 |

每批在隔离环境保存变更前配置和镜像摘要，复测受影响的客户端、Server 和控制台。首批保留表结构及历史数据。若出现定价目录缺失、权限异常、成员 Key 不可用、付款后交付卡住或账务差异，暂停放量，恢复该批配置或上一个已验证镜像。核对切换期间新增订单、订阅、额度、任务和用量游标后再恢复写入。
