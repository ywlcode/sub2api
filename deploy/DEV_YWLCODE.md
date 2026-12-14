# dev-ywlcode 分支维护与 Docker 发布

本指南用于 `ywlcode/sub2api` 的 `dev-ywlcode`：从上游挑选提交、构建一份镜像，再按 **ecos 独立站 → bosc 主站 → 当前配对从站** 的顺序发布。每站先验收完整请求，再切下一站；主从对内须验证新主与旧从混跑。PostgreSQL、Redis 的容器、持久数据和站点身份沿用原部署。详见 [部署顺序要求](README.md#强制部署顺序)。

2026-12-05 迁移后，`boscserver` 指向现役新主；`oldboscserver` 是旧硬件，不是发布目标，也不能直接用旧库回退。

### 现役部署核对（2026-12-12，北京时间）

| 站点 | Compose 工作目录 | 应用容器 / 网络 | 应用启动 |
| --- | --- | --- | --- |
| `ecosserver` (`standalone`) | `/root/sub2api-deploy`，`docker-compose.yml` | `sub2api` / host | 14:11:45 |
| `boscserver` (`primary:bosc`) | `/root/sub2api-deploy`，`docker-compose.yml` + `docker-compose.override.yml` | `sub2api` / host | 14:13:44 |
| `xs199` (`secondary:office`) | `~/sub2api-bosc-secondary`，`compose.yaml` + `compose.override.yaml` | `sub2api-bosc-secondary` / `sub2api-site-egress` | 14:24:27 |

三站应用 Compose 服务名均为 `sub2api`。本次只读核对时均运行 `sub2api-ywlcode:e52c5db11`，OCI revision、镜像内容和平台一致，应用均为 healthy。从站具体出口见 [主从站说明](SITES.md#从站出口代理)。这些是核对记录；下次发布以运行容器和现役配对为准，不把表中的 SHA 当成部署参数。

## 仓库、分支与发布边界

| 名称 | 用途 |
| --- | --- |
| `upstream` | `https://github.com/ranxi2001/sub2api.git`，获取上游更新 |
| `upstream/production` | 上游功能与修复的候选来源；只挑选审查通过的提交移植 |
| `origin` | 自己的 `ywlcode/sub2api` fork；当前通过 HTTPS 获取、SSH 推送 |
| `dev-ywlcode` | 在上游基础上保留自用功能和维护文档 |

不要把本地 `production` 或 `origin/production` 当成已经同步的最新上游。定期 fetch `upstream/production`，评估其中适合自用站点的功能和 bug 修复，并按依赖顺序 cherry-pick 到 `dev-ywlcode`。不 rebase，也不把整条 `upstream/production` 合并进来。自用修改按功能保持独立提交，减少无关格式调整；上游已实现等价功能时，核对行为和数据兼容后再决定是否移除本地补丁。

Cherry-pick 会为移植的改动创建新的提交 SHA；既有 `dev-ywlcode` 历史不改写。已部署提交应保留独立、不可移动的标签，例如 `deploy-ywlcode-<提交短 SHA>`，并保留对应镜像。不要用 `v*` 标签代替自用部署标记，仓库的 Release 工作流会匹配这类标签。

## 本机 Docker 测试网络约束

**本机测试不得占用 `node*`、`open*` 或其他公司内网地址所在的网段。** Docker 网桥创建的直连路由可能优先于公司网关，即使容器已经停止也会继续影响 SSH。`internal: true` 只限制容器网络对外访问，不能避免网段冲突。

| 已知用途 | 必须避让的网段 |
| --- | --- |
| `node*`（如 node033、node036） | `172.19.0.0/16`，已配置主机位于 `172.19.20.*` |
| `open*`、EDA 机器 | `172.28.0.0/16`，已配置主机位于 `172.28.9.*`、`172.28.10.*` |
| 开发机公司网卡 | `172.38.8.0/22`，包括开发机 `172.38.8.109` |

本机**新建测试网络统一避开整个 `172.16.0.0/12`**，同时避开表中的公司接入网段及实际 LAN、Wi-Fi、VPN 和 SSH 目标网段。上表是已知禁用范围，不是完整公司网络清单；不能认为某个 `10.*` 或 `192.168.*` 网段天然安全。

1. 启动前读取 `~/.ssh/config` 及其 Include，核对 `ip -4 route show table all`、`ip -6 route show table all`、`ip rule show` 和全部 `docker network inspect` 的 IPAM。公司远端网段可能只有默认路由，不能仅凭路由表中没有专用条目就认定可用。
2. 为本轮项目显式配置经核对的小网段（按实际容器数量选择 `/27`、`/24` 等），记录项目、网段和现有路由。Compose 必须设置 `networks.*.ipam.config[].subnet`；Testcontainers 和临时测试容器也须使用已核对的网络。不能依赖 Docker 自动选段；无法控制网络创建的测试应放到独立环境执行。
3. 启动前后分别执行 `ip route get 172.19.20.33`、`ip route get 172.19.20.36`、`ip route get 172.28.9.106`，确认仍走预期公司网卡或 VPN，而不是 `docker0`、`br-*`，并测试对应 TCP 22 端口。若原本就不通，记录基线，不能把测试后的相同失败宣称为连通性通过。出现新冲突立即清理本轮网络，不能用改 SSH 地址或添加更具体的临时路由掩盖。
4. 实验结束执行对应项目的 `docker compose down`，或按本轮标签移除容器和专属网络；仅 `stop` 不算完成清理。需要保留的数据库命名卷和证据继续保留，未经确认不使用 `down -v`。最后再次检查 Docker 网络、路由和 SSH 端口。

不得为了清理测试而执行全局 `docker system prune`／`network prune`、重启 Docker 或重建正式 `sub2api-bosc-secondary` 网络。已有正式从站不属于测试清理范围；调整 Docker daemon 默认地址池也不属于普通测试步骤。

## Cyber 平台隔离与固定提示

所有平台的上游 `cyber_policy` 都保留内部审计、脱敏证据和运维错误记录。只有有效平台为 OpenAI 的命中会创建本地会话封禁；检查已有封禁时也按当前有效平台判断，历史无平台标记仅对 OpenAI 生效。DeepSeek 等平台的命中不创建本地会话封禁，用户切换到这些平台不受 OpenAI 会话标记阻拦。

本地封禁及识别出的 Cyber 错误统一使用固定提示 `cyber-security, 请更换无风控模型或开启新会话`。HTTP、SSE 和 WebSocket 都不向用户透传供应商的 message、code 或原始正文，也不调用错误透传规则；内部分类和审计保留脱敏后的原始证据。多行 SSE 先收齐完整事件再识别，不能逐行漏过错误。

普通非 Cyber 上游 HTTP 403 继续按平台、启用状态和优先级匹配既有错误透传规则。会话已被封禁的拒绝不重试、不冷却上游账号，也不算一次新的 Cyber 命中。

修改或同步相关代码后，可运行专项回归：

```bash
cd backend
go test -tags=unit ./internal/service ./internal/handler -run 'TestForbidden|TestCyberPolicy|TestUpstreamSessionBlocked|Test.*CyberPolicy|Test.*Passthrough.*Platform' -count=1
```

## 从 production 挑选并 cherry-pick 改动

以下命令从仓库根目录、在同一个 Bash 终端中分块执行。每块成功后再继续；不要在生产部署目录操作 Git。

### 主从站的字段兼容要求

上游移植涉及主从站代码、配置或数据契约时，按以下要求审查。实现使用固定字段契约，配置和事件分别校验；新增字段能否安全混跑须逐项审查并通过真实新旧二进制测试，不能仅凭协议版本相同判断。历次字段分类和测试口径见 [2.21.5 升级记录](REBASE_2.21.5.md) 与 [2.21.6 升级记录](REBASE_2.21.6.md)。架构职责见 [主从站说明](SITES.md)，仓库约定见 [AGENTS.md](../AGENTS.md)。

同步协议维护明确、固定的字段清单，独立于物理表的所有列及列顺序。禁止因为 `SELECT *`、整行 `to_jsonb` 或动态列枚举，让未审查的新字段自动成为同步协议。配置行、账号 `extra`/`credentials`、settings 和网关配置中的新增语义都需要审查，不能只比较 SQL 列名。

每次挑选的提交都要检查新增、删除、改名、类型、默认值及语义变化，留下可复核的字段清单；涉及主从契约时，结合该功能依赖的提交一起审查：

| 字段类别 | 同步与升级要求 |
| --- | --- |
| 本地路由、鉴权、权限、并发、余额、订阅、计费所需字段 | 必须包含在同步契约中，并接入从站实际读取逻辑及缓存失效；仅落库不等于功能支持 |
| 可选配置字段 | 旧从站允许忽略不认识的字段；新从站对缺失字段使用经过审查的兼容默认值 |
| 用量、错误、耗时等可选明细字段 | 新主站接收旧从站上报时允许缺失，使用明确默认值或保留未知；不能把缺失耗时记成实际测量的 0 毫秒 |
| 代理、连接池、数据库、Redis、存储和资源预算等节点配置 | 留在本节点，避免把主站网络或内存配置复制到从站 |
| 后台展示、登录支付等无需从站执行的字段 | 明确标记不参与同步；添加它们不应导致从站失去租约 |

字段清单至少记录来源、用途、分类、是否必需、缺失默认值、旧从站行为、消费者及缓存、回归用例。新增字段必须由自动审查/测试提示并明确分类；不能以“数据库已经有列”或“JSON 会忽略未知字段”代替审查。必需字段缺失、类型不兼容和不支持的破坏性语义应明确报错。身份、权限、余额和扣费依据不得因兼容处理变成零费用或无限额度。

固定升级顺序为 **新主站 + 旧从站 → 新主站 + 新从站**：

1. 主站先切换后，旧从站须能继续安装它认识的配置、忽略新增可选字段并正常续租。现有鉴权、路由和计费行为保持正确。
2. 从站稍后切换时，必须自动补齐并应用新增同步字段。若旧从站已推进增量游标，不能因此永远漏装这些字段；用经过验证的全量重装或投影版本机制解决，并核对首次同步大小、分页和耗时。
3. 新主站接收旧从站请求明细时，对缺失可选字段采用明确默认值或不写入该列以使用数据库默认值；区分缺失与显式 `null`，更新旧记录时不能意外覆盖已有新字段。
4. 配置兼容与账单事件兼容分别检查。配置有差异不应阻塞仍可正确解析的历史账单；保留原始事件、摘要、命名空间、回执和扣费去重，不因补默认值改变同一事件的身份或重算历史费用。
5. 如果新增路由/权限/限额无法由旧从站等价执行，升级窗口内保留经验证的旧语义，新增能力在从站具备支持后启用；无法兼容时明确拒绝不支持的处理并报告原因，不能让旧从站静默绕过新规则。

兼容测试至少覆盖：新主站增加可选列而旧从站仍工作；增加 JSON/策略字段后旧从站忽略；旧从站省略新增明细字段而新主站正确导入；从站升级后补齐字段并影响真实路由；必需字段缺失被拒绝；列顺序不同不影响兼容；旧库升级与全新从站安装；上报丢 ACK、重复/乱序事件、两端重启后不重扣不丢账；主站不可达后 20 分钟停服并在恢复后续传。从站停机不应影响主站模型请求。仅允许新增可选字段时保持兼容版本；破坏性变化需要独立协议/语义版本及明确的过渡策略。

集成时还需核对鉴权快照版本撞号、新字段是否进入缓存、Wire 生成代码、新后台任务的 `RunsBackgroundJobs()` 门控、网关中间件顺序、动态配置读取和请求体内存预算。保留火山三协议隔离、thinking/reasoning、summary/compaction、call_id、工具历史及首内容立即 flush 的回归。已部署迁移的完整文件名和内容不得改变。

### 升级前后的性能对照

对网关热路径、鉴权、主从同步、计费、数据库访问等运行时改动，要对比移植前定制版与 cherry-pick 后候选版，不能只与上游原版比较，也不能只跑单元测试或 CI。移植前保存 `dev-ywlcode` SHA、不可变镜像、有效配置、工具链和相关性能基线；文档或不影响运行时行为的小型修复按实际影响执行针对性验证。

- 两版使用相同硬件、容器 CPU/内存限制、数据库规模、配置、账号路由、上下文、输出预算、思考强度、协议及网络条件。记录缓存冷启动与预热后的结果，重复采样确认差异；不能通过减少功能、放宽额度或改变并发口径来制造性能提升。
- 使用隔离模拟上游测量本地处理开销，再用真实上游做端到端验证，区分服务开销与公网、上游抖动。真实测试保留相同 TPM 限制和启动节流，记录实际在途峰值。
- 覆盖主站直连、从站本地 DeepSeek、从站按体积分档压缩转发 GPT、并发模型请求下的配置续租与账单上报。按 400 个合成用户、从低并发逐步到 200 并发并探测 200 以上的负载；包含约 100K 输入上下文和固定输出预算。具体模型、推理强度、输出 token 数在测试前冻结并写入结果。
- 每条请求记录上传、排队、首个可见推理/正文内容和完整响应耗时，汇总平均、P50/P95/P99、吞吐、错误率及取消/流中断。首字口径须一致，不能把空 SSE 条目或 HTTP 200 当成成功输出。
- 采集 CPU、RSS/峰值内存、GC、数据库 QPS/等待、鉴权/配置缓存命中、连接数，以及同步全量/增量压缩前后字节、续租延迟和 outbox 积压/追平速度。特别检查旧优化是否被冲突处理覆盖、新正文预算是否引入 503、后台任务是否误在从站启动。
- 在独立链路注入延迟、丢包、断流，验证模型转发不拖住续租、账单重传不重复扣费、单方宕机行为和恢复时间。不得在生产链路或主机网卡注入故障。
- 使用 Codex、Claude Code、OpenCode、dsh 验证实际工具调用与压缩；分别覆盖 GPT 转发（含大请求体限速）和 DeepSeek 本地处理，包含 OpenAI 与非 OpenAI 的不同压缩路径。执行前核对当前客户端能力，不宣称不存在的协议组合通过。

结果必须列出旧/新 SHA、环境、负载、样本数、指标绝对值与差值、原始证据位置和未覆盖项。测试前确定验收口径及允许波动；明显退化需定位、修复并复测。没有集成压测数据时只能报告尚未验证，不能承诺无性能下降。实验使用独立 Docker 项目及数据，不影响现有站点；参考 [主从故障实验](tests/site-lab/README.md)，它本身不代表已覆盖本节全部场景。

### 1. 核对分支并固定上游版本

```bash
git switch dev-ywlcode
git status --short --branch
git remote -v
test -z "$(git status --porcelain)"
git fetch upstream production
git fetch origin dev-ywlcode
ywlcode_before_sha=$(git rev-parse HEAD)
ywlcode_remote_before=$(git rev-parse origin/dev-ywlcode)
git merge-base --is-ancestor "$ywlcode_remote_before" "$ywlcode_before_sha"
ywlcode_target_sha=$(git rev-parse 'upstream/production^{commit}')
git show -s --format='%H %cs %s' "$ywlcode_target_sha" "$ywlcode_before_sha"
```

工作区必须干净，且本地应包含远端 `dev-ywlcode` 的全部提交。若远端有本地没有的提交，先停下核对；禁止 force push 覆盖它们。固定本次 production SHA，后续审查和测试都以该 SHA 为准。

### 2. 筛选完整改动并检查依赖

```bash
git cherry -v dev-ywlcode "$ywlcode_target_sha"
git log --oneline --no-merges "$ywlcode_before_sha..$ywlcode_target_sha" -- backend/internal/service
git show --stat --summary <候选 SHA>
git show --format=fuller --find-renames <候选 SHA>
```

只移植确实需要的功能或 bug 修复，不执行 `git merge upstream/production`。确认候选改动的完整 PR 内容、依赖提交、后续修复、测试、配置和数据库迁移；按依赖顺序选择提交。`git cherry` 中 `-` 表示检测到等价 patch，可用于避免重复移植，仍要人工确认语义一致。

普通提交用其精确 SHA。对于多提交 PR，按原顺序移植完整且必要的提交组；不要只拿一个会依赖未移植前置提交的尾部修复。默认不直接 cherry-pick merge commit；若必须这样做，先核实父提交，并明确选择主线父提交（通常为 `-m 1`），审查相对该父提交的完整差异。

检查 migration 的完整文件名、内容和执行顺序。已在任一需维护环境执行的 migration 不改名、不改内容、不重编号；如与上游 migration 或 schema 冲突，先设计新增兼容 migration。

### 3. 备份当前分支并 cherry-pick

```bash
ywlcode_backup="backup/dev-ywlcode-before-picks-$(date -u +%Y%m%dT%H%M%SZ)"
git branch "$ywlcode_backup"
git cherry-pick -x <按依赖顺序排列的提交 SHA>
```

`-x` 会在新提交说明中保留上游来源 SHA，便于追溯。遇到冲突时按功能语义合并并补测试，然后 `git add` 冲突文件并运行 `git cherry-pick --continue`。无法安全完成时运行 `git cherry-pick --abort` 回到本次移植前状态；不要用 `--skip` 掩盖遗漏，也不要用 rebase 或整线 merge 解决。

### 4. 审查、验证并推送

```bash
git diff --check
git diff --stat "$ywlcode_before_sha..HEAD"
git log --oneline "$ywlcode_before_sha..HEAD"
```

确认最终差异只包含本次选定的功能及必要依赖，运行相关单元、集成和前端测试。改动触及网关热路径、鉴权、主从同步或计费时，补充相应协议兼容、账单故障恢复及性能验证；细则见本节的字段兼容和性能对照要求。随后推送普通新增提交并按部署文档核对该精确 HEAD 的全部适用 CI：

```bash
git push origin dev-ywlcode
```

Cherry-pick 产生新 SHA，不改变已有分支历史，因此不需要 force push。若普通 push 被拒绝，先 fetch 并核对新增远端提交；不得改用 `--force`，也不得 rebase。只有待发布 SHA 的全部适用 CI 通过后，才能构建镜像。

### 内容审核定制的既有行为参考

只有候选改动触及内容审核、封禁范围或对应网关路径时，才运行这组专项回归。移植时重点复核 `ban_scope` 旧配置兼容、OpenAI 专属封禁不禁用整个账号、封禁归属与解封版本围栏，以及管理页面/API/数据库迁移的一致性；“请求惩罚策略”是独立机制，不随内容审核改动一并改变。

```bash
(
  cd backend
  go test -tags=unit ./internal/service ./internal/repository ./internal/handler ./internal/server/routes ./migrations \
    -run 'Test.*(Moderation|SecurityPlatform|GatewayRoutes|GatewayPOSTRoute|ResponsesWebSocketHas)' -count=1
)
```

需要数据库和前端回归时使用隔离测试环境，并确认测试没有因 Docker 不可用而跳过：

```bash
(
  cd backend
  go test -tags=integration ./internal/repository \
    -run 'TestModeration(Platform|EmailMigration|MailManagement)' -count=1 -v
)
pnpm --dir frontend install --frozen-lockfile
pnpm --dir frontend exec vitest run \
  src/views/admin/__tests__/RiskControlView.spec.ts \
  src/components/admin/moderation/__tests__/ModerationUsers.spec.ts \
  src/i18n/__tests__/localeKeyCompleteness.spec.ts
pnpm --dir frontend run build
```

测试名称和路径可能随上游变化；更新命令时确认目标用例实际运行，不能把 `no tests to run` 或跳过结果记为通过。

## 数据库迁移不能因上游移植而重编号

本项目在 `schema_migrations` 中按**完整文件名和内容校验和**跟踪迁移，并按文件名排序执行。上游也出现数字前缀 `307`，不等于必然冲突；需要检查完整文件名、依赖顺序和字段语义。

`307_content_moderation_platform_bans.sql` 添加：

- `content_moderation_user_state.openai_blocked`，默认 false。
- `content_moderation_logs.ban_scope`，默认 `all`。

迁移一旦在任一需继续维护的环境执行，就保留其文件名和内容。不要为了与上游编号连续而改名、删除或改写，也不要修改数据库中的 checksum 绕过启动校验。之后的结构调整新增迁移；遇到上游同名文件或同字段不同语义时，先设计兼容方案，不能简单选择一边。

## 本地构建分支镜像

构建前先提交所有应包含的源码，确认位于 `dev-ywlcode` 且工作区干净。镜像标签、程序版本和 revision 都绑定实际构建提交，避免浮动的 `latest` 或仅有分支名的标签。

### 按 Wi-Fi 状态选择代理或直连 SSH

SSH／SCP 参数按目标区分。`boscserver` 必须保留工作站 `~/.ssh/config` 的 `ProxyCommand` 和固定主机公钥检查；其正常及经 rainyun 的备用 SSH 路径都使用本机 `127.0.0.1:10800`，**没有直连回退**。`ecosserver` 有独立于 bosc 的 SSH 路径，可按实际情况使用其 SOCKS5 配置或明确直连。`xs199` 走公司内网直连。检查实际目标成功后再传输；任何操作均禁止直接或间接使用 `172.38.10.199:7990`，也禁止连接该端口做探测。

在同一个 Bash 终端初始化三套参数。下面的 ecos 回退只适用于已确认的服务器直连路径；bosc 不继承这套参数。`StrictHostKeyChecking=yes` 要求主机密钥已通过可信渠道核对并写入 `known_hosts`。

```bash
ywlcode_ssh_base=(-o BatchMode=yes -o ConnectTimeout=10 -o ControlPath=none -o StrictHostKeyChecking=yes)
ywlcode_bosc_ssh=("${ywlcode_ssh_base[@]}")
ywlcode_direct_ssh=("${ywlcode_ssh_base[@]}" -o ProxyCommand=none -o ProxyJump=none)
ywlcode_xs_ssh=("${ywlcode_direct_ssh[@]}")
ywlcode_ecos_ssh=("${ywlcode_direct_ssh[@]}")
if LC_ALL=C nmcli -t -f TYPE,STATE device status 2>/dev/null |
  awk -F: '$1 == "wifi" && $2 == "connected" { connected=1 } END { exit !connected }'; then
  if ssh "${ywlcode_ssh_base[@]}" ecosserver 'printf "ecos-proxy-ok\n"'; then
    ywlcode_ecos_ssh=("${ywlcode_ssh_base[@]}")
  fi
fi
ssh "${ywlcode_ecos_ssh[@]}" ecosserver 'printf "ecos-ssh-ok\n"' || exit 1
ssh "${ywlcode_bosc_ssh[@]}" boscserver 'printf "bosc-ssh-ok\n"' || exit 1
# 完整发布保留默认值；仅本次不涉及从站时，在执行本段前设置本变量为 no。
# 配对已换机时先核实现役目标及批准路径，再替换下面的 xs199。
if [ "${ywlcode_include_secondary:-yes}" = yes ]; then
  ssh "${ywlcode_xs_ssh[@]}" xs199 'printf "secondary-ssh-ok\n"' || exit 1
fi
```

bosc 的批准路径不可用时停止本次发布并排查；不要用 ecos 的直连参数或其他未经批准的代理继续。构建代理是另一套配置；使用构建或下载工具前也要核对环境变量和实际出口，SSH 参数不会改变它们。

```bash
git switch dev-ywlcode
git status --short --branch
test -z "$(git status --porcelain)"
ywlcode_commit=$(git rev-parse HEAD)
ywlcode_sha=$(git rev-parse --short=9 HEAD)
ywlcode_version=$(tr -d '\r\n' < backend/cmd/server/VERSION)
ywlcode_image="sub2api-ywlcode:${ywlcode_sha}"
ywlcode_archive="/tmp/sub2api-ywlcode-${ywlcode_sha}.tar.gz"
```

以下构建命令适用于当前 Linux 开发机：本机代理使用 loopback 地址，因此让构建步骤使用 host 网络并传入现有代理变量。否则容器中的 `127.0.0.1` 指向构建容器自身，曾导致 Alpine 依赖下载报 `Connection refused`。没有本机代理、或在其他环境构建时，应按实际网络去掉或调整这些网络参数，不必修改仓库 Dockerfile。

```bash
docker buildx build \
  --platform linux/amd64 \
  --network host --allow network.host \
  --build-arg HTTP_PROXY --build-arg HTTPS_PROXY --build-arg ALL_PROXY \
  --load --progress plain \
  --build-arg VERSION="${ywlcode_version}-ywlcode.${ywlcode_sha}" \
  --build-arg COMMIT="$ywlcode_commit" \
  --label org.opencontainers.image.source=https://github.com/ywlcode/sub2api \
  --label org.opencontainers.image.revision="$ywlcode_commit" \
  -t "$ywlcode_image" .

docker run --rm --network none "$ywlcode_image" -version
docker image inspect "$ywlcode_image" \
  --format '{{.Os}}/{{.Architecture}} revision={{index .Config.Labels "org.opencontainers.image.revision"}}'
```

确认输出是 `linux/amd64`，程序 commit 和 revision 都与本次构建 SHA 一致。`-version` 只验证程序和镜像启动入口，不代表已经在生产数据库上完成升级或业务验收。

### 发布镜像禁止携带本机代理

**构建、下载和 SSH 上传的代理仅用于对应操作，发布镜像的运行环境不得预设 `HTTP_PROXY`、`HTTPS_PROXY`、`ALL_PROXY` 及其小写形式。** Wi-Fi 连接时仍可按上一节使用 `10800`；这里检查的是镜像中的默认环境变量。

2026-11-15 部署曾复用带有 `127.0.0.1:10800` 代理变量的本机旧镜像，导致服务器上的 `wget` 健康探测误走不存在的代理。程序 `/readyz` 已正常响应，Docker 健康状态仍不通过，最终触发自动回退。修正产物 `737ea559f-r2` 已清空这些变量。

优先使用仓库 Dockerfile 构建。复用旧运行层会继承它的 `ENV`；`docker commit` 也可能保留容器环境，包括 Docker 客户端 `~/.docker/config.json` 自动注入的代理。仅在宿主机执行 `unset`、只改变 SSH 传输路径或补充 `NO_PROXY`，都不能代替检查最终镜像。

镜像变量已清空也不代表 `docker run` 启动后的环境一定为空：本机 Docker 客户端仍可能自动注入代理。因此下面的镜像检查和服务器实际探测都要执行，不要将本机临时测试容器直接 `commit` 为发布产物。

导出归档前，以及各发布节点导入镜像后，在各自主机上将 `ywlcode_image` 设为候选镜像标签，执行以下检查。失败时先修正镜像，不进入应用切换；命令只输出变量名，不打印可能含凭据的代理地址：

```bash
docker image inspect "$ywlcode_image" | python3 -c '
import json
import sys

image = json.load(sys.stdin)[0]
proxy_names = {"http_proxy", "https_proxy", "all_proxy"}
bad = []
for entry in image["Config"].get("Env") or []:
    name, _, value = entry.partition("=")
    if name.lower() in proxy_names and value:
        bad.append(name)
if bad:
    sys.exit("禁止发布：镜像带有非空代理默认值：" + ", ".join(bad))
print("镜像代理检查通过")
'
```

确需复用已有运行层时，在**最后一个 `FROM` 之后**显式覆盖继承值；清理步骤必须进入最终镜像，不能只写在构建阶段：

```dockerfile
ENV HTTP_PROXY="" HTTPS_PROXY="" ALL_PROXY="" \
    http_proxy="" https_proxy="" all_proxy=""
```

重建使用新的不可变标签和归档名称，重新校验程序 commit、revision、二进制与归档 SHA256，再重复上述代理检查。不要覆盖旧发布标签或改写回退镜像。确有需要的服务器运行代理由该服务器配置显式提供，并核对 Compose、`.env` 和 Docker 客户端配置没有重新注入开发机地址。

双机切换前，分别在服务器上用候选镜像检查实际运行环境，并使用镜像内的 `wget` 探测现有服务。此命令适用于现有 Linux、宿主机 IPv4 8080 端口部署；临时容器使用 host 网络访问仍在运行的旧服务，不启动第二个应用，也不挂载数据库或数据目录。使用 `127.0.0.1` 避免宿主机 `localhost` 解析为 IPv6 后，误测未监听的 IPv6 端口。不要在探测命令中临时覆盖代理变量，以免掩盖镜像或 Docker 客户端注入的问题：

```bash
docker run --rm --pull never --network host --entrypoint sh "$ywlcode_image" \
  -c '
for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
    if [ -n "$(printenv "$name")" ]; then
        echo "禁止发布：运行时注入了 $name" >&2
        exit 1
    fi
done
wget -q -T 5 -O /dev/null http://127.0.0.1:8080/health
'
```

如果候选镜像的探测工具或宿主机发布端口改变，应相应调整命令。这里仅验证镜像中的探测工具和网络环境；切换后仍须确认新容器的原始 `Healthcheck.Test` 通过并达到 healthy、`/readyz` 正常，再完成真实用户响应验收。

## 阶段 A：准备镜像

以下步骤只上传、校验和加载镜像，不修改运行配置，不切换应用。先准备 ecos 和 bosc；完整发布还要在切主站前为配对从站加载同一归档。

### 导出、传输和校验

```bash
set -o pipefail
docker image save --platform linux/amd64 "$ywlcode_image" | gzip -1 > "$ywlcode_archive"
```

上一条必须成功后再继续。校验文件使用相对文件名，便于在服务器的部署目录直接验证：

```bash
(
  cd /tmp
  sha256sum "sub2api-ywlcode-${ywlcode_sha}.tar.gz" \
    > "sub2api-ywlcode-${ywlcode_sha}.tar.gz.sha256"
)
scp "${ywlcode_ecos_ssh[@]}" "$ywlcode_archive" "${ywlcode_archive}.sha256" ecosserver:/root/sub2api-deploy/ &
ywlcode_ecos_upload=$!
scp "${ywlcode_bosc_ssh[@]}" "$ywlcode_archive" "${ywlcode_archive}.sha256" boscserver:/root/sub2api-deploy/ &
ywlcode_bosc_upload=$!
ywlcode_upload_status=0
wait "$ywlcode_ecos_upload" || ywlcode_upload_status=1
wait "$ywlcode_bosc_upload" || ywlcode_upload_status=1
test "$ywlcode_upload_status" -eq 0
```

两次上传都成功后，在两机分别执行校验及导入；任一步失败都不得进入应用切换：

```bash
(
  for ywlcode_host in ecosserver boscserver; do
    if [ "$ywlcode_host" = boscserver ]; then
      ywlcode_host_ssh=("${ywlcode_bosc_ssh[@]}")
    else
      ywlcode_host_ssh=("${ywlcode_ecos_ssh[@]}")
    fi
    ssh "${ywlcode_host_ssh[@]}" "$ywlcode_host" "cd /root/sub2api-deploy && sha256sum -c sub2api-ywlcode-${ywlcode_sha}.tar.gz.sha256 && docker load -i sub2api-ywlcode-${ywlcode_sha}.tar.gz && docker run --rm --network none sub2api-ywlcode:${ywlcode_sha} -version && docker image inspect sub2api-ywlcode:${ywlcode_sha} --format '{{.Id}} revision={{index .Config.Labels \"org.opencontainers.image.revision\"}}'" || exit 1
  done
)
```

各节点核对同一份归档 SHA‑256、运行平台、程序 commit 和 OCI revision。若 Docker 存储后端显示不同的 Image ID，先区分本机显示的是配置摘要还是 OCI 清单或索引摘要，再核对同平台的实际镜像配置摘要与 RootFS 层；不要因显示 ID 不同就重传，也不能只比较标签。`SUB2API_IMAGE` 填已加载的本地镜像标签。

完整发布同时把同一归档和校验文件传到 xs199 已确认的可写发布目录（现役项目工作目录为 `~/sub2api-bosc-secondary`）。在从站用同样的 `sha256sum -c`、`docker load`、离线 `-version` 和镜像配置检查预置，保留旧标签。此时只上传、校验和加载，尚不改变 `.env` 或运行服务。两台公网服务器分别通过上文的[镜像代理检查与健康探测](#发布镜像禁止携带本机代理)，从站也完成产物预置后，才进入切换。

## 三站快速切换

**ecosserver、boscserver、配对从站的常规镜像发布和回退，每站必须在 10 秒内恢复接收新请求。旧应用退出最多占用其中 3 秒，禁止等待所有请求排空。** 在旧应用仍服务时完成镜像预置、配置核对、回退准备和 dry-run。确认只重建 `sub2api` 后立即执行切换。

- 手动命令和发布脚本的 dry-run、正式切换、自动及手动回退都必须向 `docker compose up` 显式传入 `--timeout 3`。复用历史脚本时检查实际参数。超过 3 秒，Docker 会强制终止仍在运行的旧容器，未完成的 HTTP、SSE 或 WebSocket 请求可能中断。
- **计时起点**为服务器执行正式 `docker compose up` 前一刻。用同一台机器的单调时钟连续计时，包含旧容器退出、新容器创建、启动、迁移和就绪所需时间。重试沿用首次起点。
- **计时终点**为确认新容器 ID 和目标镜像后，新实例 `/readyz` 返回 HTTP 200 且 `status=ready`，同时本站用户入口已能将新请求送达该实例。切换前启动独立探测，切换中每 0.5 秒检查一次。可通过本站入口用已授权的 `GET /v1/models` 请求核对成功响应及实例归属，排除缓存、旧实例或其他站点代答。按两项均通过的时间计算耗时，缺少证据时标记为未验证。
- **超过 10 秒即判该站切换超时，暂停后续站点。** 立即检查启动、迁移和入口路由。若服务仍不可用且回退兼容，立即执行预先准备的应用回退。记录原始超时、回退耗时和实际恢复时间。
- 单独记录 Docker healthy 和首条真实模型请求完整结束的时间。就绪探测与入口验证须在 10 秒内完成，随后按下文完成业务验收再切下一站。
- 2026-12-14 的 xs199 发布曾沿用 `stop_grace_period: 120s`，旧应用等满 `server.graceful_shutdown_timeout: 90` 才退出，发起切换到健康验收耗时 97.39 秒。即使旧容器保留这些配置，本次重建也必须显式指定退出宽限。

涉及共享 Redis 命名空间的 API Key 有效 TTL 变更时，单独按 [TTL 迁移流程](README.md#api-key-并发槽位-ttl-与升级切换) 执行，避免长短租约混用。

## 阶段 B：先切换 ecosserver

先登录 `ecosserver`；本阶段不得在 `boscserver` 修改 `.env` 或重建应用。

### 修改当前服务器的 .env

只修改服务器 `/root/sub2api-deploy/.env` 中的 `SUB2API_IMAGE`，值必须与本次加载的镜像标签一致。例如已经构建过的功能提交：

```dotenv
SUB2API_IMAGE=sub2api-ywlcode:3f751ce65
```

此例中的 SHA 不是固定发布版本。下次构建了新提交，就填对应的新标签；不要把新产物继续标成旧 SHA。同一源码 SHA 也可能因为基础镜像或构建时间不同而生成不同产物，已验证的旧镜像和归档应保留；需要重做构建时使用额外构建标识区分，并记录新的归档校验和。

保持现有 Compose 服务名、host 网络、`127.0.0.1:8080` 监听、数据挂载和 Nginx 配置。不要覆盖 `.env` 或 `data/config.yaml`，不要重新生成现有 JWT、TOTP 加密密钥及数据库/Redis 凭据。它们不是新镜像构建的一部分，也不能提交到 Git。

仅修改 `.env` 不会改变现有容器。`docker compose restart sub2api` 也不能替换镜像或应用新的容器环境变量，需要下一阶段的重新创建。

### 切换当前服务器的应用

这一阶段与准备镜像、修改 `.env` 是独立操作。执行前确认将进行应用切换，可能短暂中断请求，现有流式和 WebSocket 连接也可能断开。本流程不自动备份 PostgreSQL 或 Redis。发布前按迁移风险核对最近可用备份和回退方式。

在服务器部署目录先记录依赖容器身份，并只读模拟更新范围：

```bash
cd /root/sub2api-deploy
docker inspect --format '{{.Name}} {{.Id}} {{.State.StartedAt}}' sub2api-postgres sub2api-redis
docker compose --dry-run up -d --no-deps --no-build --pull never --timeout 3 sub2api
```

模拟输出应只涉及应用 `sub2api`。确认后再实际执行：

```bash
docker compose up -d --no-deps --no-build --pull never --timeout 3 sub2api
```

- `sub2api` 指定唯一更新目标，`--no-deps` 跳过 PostgreSQL、Redis 等依赖服务，`--pull never` 要求使用本地已经加载的镜像。
- 不使用整套 `docker compose up -d`、整套 pull、`down -v` 或重新初始化脚本。它们超出应用更新范围；现有依赖容器使用的镜像 digest 与 `.env` 中的浮动标签也可能不同。
- **不重建数据库容器不代表数据库没有变化。** 新应用启动会连接 PostgreSQL 并自动执行尚未应用的迁移，正常运行时也会读写 Redis。每次按当前运行 SHA 到目标 SHA 审查新增迁移和旧版兼容性，不用历史迁移编号代替审查。

### 切换后验证

```bash
docker compose ps
curl --fail --silent --show-error http://127.0.0.1:8080/health
curl --fail --silent --show-error http://127.0.0.1:8080/readyz
docker exec sub2api /app/sub2api -version
docker inspect --format '{{.Name}} {{.Id}} {{.State.StartedAt}}' sub2api-postgres sub2api-redis
```

等待应用达到 healthy，确认健康接口成功、实际 commit 与目标镜像一致、数据库迁移成功，并与更新前记录比较 PostgreSQL/Redis 的容器 ID 和启动时间。`compose up -d` 返回成功不等于这些检查已经通过。需要日志时查看 `docker compose logs --tail 100 sub2api`，分享前先脱敏。

### ecosserver 的真实用户请求验收

服务检查通过后，还必须观察至少一个**新版启动后进入的真实用户模型请求**，确认上游处理和下游响应均正常结束。可以观察已有生产流量；主动发起请求时使用已获授权的测试用户／Key，不创建新凭据或修改账号策略来绕过验收。

发布记录至少包含：目标 commit、容器启动时间、请求 ID、请求开始及完成时间、模型、最终状态，以及能证明响应正常完成的日志／诊断证据。流式请求应有正常终止证据，且没有流中断、客户端取消或下游写入错误。记录证据时不保存 API Key、提示词或用户内容。

只有 `/health` 成功、模型列表可访问、首字已输出或用量已入库，都不算完整响应验收。没有用户请求、请求尚未结束或证据不足时继续等待，**不得进入阶段 C**；发现故障时先修复或回退 ecosserver，保持 boscserver 继续服务。

## 阶段 C：ecosserver 验收后再切换 boscserver

核对并保存阶段 B 的服务和用户请求验收证据后，才登录 `boscserver`，按阶段 B 的步骤修改其 `SUB2API_IMAGE`，使用相同的 `--timeout 3` 做 dry-run 并只重建应用容器，再验证版本、健康、迁移及真实用户请求。

切换命令、健康检查及失败回退应通过独立 SSH／服务器端脚本执行，避免在 boscserver 模型 API 短暂不可用时依赖 Codex 再生成恢复命令。始终保留已验收的 ecosserver 和各机旧镜像；三站应用不得同时切换。

内容审查的“仅 OpenAI”需要在「内容审查 → 设置 → 命中通知 → 封禁范围」手动选择；升级不会自动改变旧配置或解除历史整号禁用。详细行为见 [内容审查用户管理](../docs/content-moderation-user-allowlists.md#内容审查封禁范围)。

## 阶段 D：主站与旧从站混跑验收后再切从站

先验证新 bosc 下旧从站仍可成功安装同步、使用原 Key 转发，并能完成本地处理及取得主站账单回执。随后在实际配对从站按其现役项目执行。xs199 保留自己的 Compose 文件和覆盖项；不要照搬主站的 host 网络、端口或 `.env`。

在 xs199 的 `~/sub2api-bosc-secondary` 中，记录应用和依赖容器身份、运行镜像与回退标签，只修改当前部署 `SUB2API_IMAGE`。示例使用已核对的两个现役文件；若部署布局发生变化，先以运行容器的 Compose 标签确认项目和文件顺序。

```bash
cd ~/sub2api-bosc-secondary
ywlcode_xs_compose=(docker compose -f compose.yaml -f compose.override.yaml)
docker inspect --format '{{.Name}} {{.Id}} {{.State.StartedAt}}' \
  sub2api-bosc-secondary-postgres sub2api-bosc-secondary-redis
"${ywlcode_xs_compose[@]}" --dry-run up -d --no-deps --no-build --pull never --timeout 3 sub2api
```

确认只会重建应用后，才执行并验收：

```bash
"${ywlcode_xs_compose[@]}" up -d --no-deps --no-build --pull never --timeout 3 sub2api
"${ywlcode_xs_compose[@]}" ps
docker exec sub2api-bosc-secondary /app/sub2api -version
docker exec sub2api-bosc-secondary wget -q -T 5 -O /dev/null http://127.0.0.1:8080/readyz
docker inspect --format '{{.Name}} {{.Id}} {{.State.StartedAt}}' \
  sub2api-bosc-secondary-postgres sub2api-bosc-secondary-redis
```

`/readyz` 只证明当时有可用同步租约。另需确认本地模型和主站转发各有完整响应、主站收到从站账单且未重复扣费；记录主从 SHA、同步和回执证据。若失败，先保留数据库、Redis、身份及 outbox，再按兼容性审查回退应用。

## 回退与后续更新

保留上一个已验证镜像及其对应配置记录。先确认旧程序与已经升级的数据库兼容。回退时加载旧产物、将 `SUB2API_IMAGE` 改为它的实际标签，按本站的[快速切换](#三站快速切换)命令带 `--timeout 3` 只重建应用并重新验收。保留新增字段不代表旧程序仍执行新策略：旧版不识别 OpenAI 专属封禁状态，回退需要同时复核审查配置和处罚行为，不自动删除迁移字段或修改 checksum。

核实回退产物的实际程序版本。2026-10-26 曾发现旧镜像标签仍为 `2.17.1`、容器内程序却已被替换为 `2.17.3`；仅凭标签无法确认回退到当时的版本。

发布完成后，下一轮 ecos 夜间任务会同步当时 bosc 的运行镜像及配置。核对 [容灾手册](DISASTER_RECOVERY.md#当前恢复点) 中 `warm-current` 的版本和验收回执；应用发布成功不等于同版本暖备已经就绪。

统一通过本分支构建镜像更新。项目后台的一键更新/版本回退当前仍指向 `ranxi2001/sub2api` 的 Release，会替换容器内二进制，不能用它维护 `dev-ywlcode`，否则会丢失定制并再次产生镜像标签与实际程序不一致的问题。

## 2026-10-26 操作记录（历史快照）

记录时间为 2026-10-26（服务器时区 Asia/Shanghai），仅反映本次已完成的准备操作，不代表未来实时状态：

| 项目 | 记录 |
| --- | --- |
| 镜像源提交 | `3f751ce6516ecc09adcf34f8da8255f7e6ab1017` |
| 已构建并加载的镜像 | `sub2api-ywlcode:3f751ce65` |
| 镜像程序版本 | `2.17.3-ywlcode.3f751ce65` |
| 服务器镜像归档 | `/root/sub2api-deploy/sub2api-ywlcode-3f751ce65.tar.gz` |
| 归档 SHA256 | `aa13e374d20bd35b6a2ef42a9b0ab83b9bce6507b3230665751559a14573acd5` |
| `.env` 中的应用镜像 | 已设置为 `sub2api-ywlcode:3f751ce65` |
| 应用切换 | 尚未实际执行阶段 B，只执行过 dry-run |
| 依赖服务 | PostgreSQL、Redis 容器保持原有 ID、启动时间，未备份或重建 |

以上是历史准备记录，不用于推断当前版本或选择当前回退镜像。

## 参考

- [Git cherry-pick：应用已有提交](https://git-scm.com/docs/git-cherry-pick)
- [Git push：明确期望值的 force-with-lease](https://git-scm.com/docs/git-push)
- [Docker Compose dry-run](https://docs.docker.com/reference/cli/docker/compose/)
- [Docker Compose up 的服务选择、依赖与拉取策略](https://docs.docker.com/reference/cli/docker/compose/up/)
- [Docker Compose restart 不应用新的容器配置](https://docs.docker.com/reference/cli/docker/compose/restart/)
