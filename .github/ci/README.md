# 按改动范围运行 CI

自用发布分支 `dev-ywlcode` 的 push 始终运行五项发布工作流的全部检查，不跳过未变更输入，也不复用旧提交结果，以满足部署文档对实际发布 SHA 的要求；`CI selection rules` 同时覆盖本分支的工作流改动。rebase 后须保留这些触发规则。`production`、PR 和标签仍使用下述上游策略。

主 CI、安全扫描、VIP 入账和多机验收先运行 `changes`。它比较 PR 的 merge base 与 head（production push 比较 before/head），仅启动相关 job。后端改动仍执行完整后端单元、集成和 lint；前端改动仍执行完整前端关键测试、类型检查和 lint。主前端固定 GitHub runner，Node 堆上限 6 GiB。

范围在 `scopes.json` 中维护，包含源码、依赖锁文件及检查使用的辅助脚本。Markdown/RST 文档不计入应用源码指纹。job 命令、runner、环境变量、权限或依赖配置变化仍会触发对应检查；仅修改触发规则、归档工作流和本选择器时由 `CI selection rules` 验证。修改某个检查的依赖范围时应同时补充范围用例，不能为了转绿漏掉依赖。

对于同一 PR 的后续提交，选择器查询原 PR 最近 30 次对应工作流，只有相关 Git 文件对象和 job 定义完全一致、且对应 job 确实成功时才复用。production 合并则检查实际父提交的已成功 job。失败、取消、跳过、未完成以及其他 PR/fork 的记录不能复用。未显式 checkout PR head 的旧任务可能测试了另一棵合并树，也不复用；当前两项多机验收采用这一保守限制，只按范围跳过。每次决策在 job summary 记录原因和旧 run/SHA；复用表示旧证据适用于相同输入，不声称新 head 已重新测试。查询失败或取不到旧提交时，受影响检查正常运行。

手动 `workflow_dispatch`、`v*` tag 以及安全扫描的每周 schedule 强制执行对应工作流的全部检查，不复用旧结果。安全数据库随时间变化，因此每周安全扫描始终保留。选择器仅使用 `contents: read`、`actions: read`，不创建虚假的成功 check。

专用回归保留功能路径；共享提示 ID、类型登记和通用翻译由主前端检查覆盖，避免一处文案变更触发多个功能的后端/截图验收。历史 feature 分支 push 入口移除，有 PR 时自动按路径运行；需要独立验收可手动触发。

验证选择器只需：

```bash
python3 -m pip install PyYAML==6.0.3
python3 -m unittest discover -s .github/ci -p 'test_*.py' -v
```

验证使用临时 Git 仓库和模拟 GitHub 返回值。分片回归会用本机 Go 在临时小模块中实际执行 5 个单元分片和 12 个集成分片，无需 Docker 或产品数据库。

## Go 测试并行与耗时报告

后端选择器分别决定 `unit-test` 和 `integration-test`。单元测试用 5 个 runner，集成测试用 12 个 `integration-shard` runner。`integration-test` 合并并验证十二片结果，`test` 仍是后端总检查。复用集成证据要求十二个 worker 和汇总 job 全部成功，且源码、helper、权重、worker 和汇总定义一致。手动、标签与发布分支 push 仍全量运行，已取消的工作流不再排队汇总。

`.github/ci/go_tests.py` 用对应 build tag 的 `go list ./...` 动态发现全部包。单元测试的 `handler` 和 `service` 各拆两组，集成测试的 `repository` 拆五组，`handler/admin`、`service` 各拆两组。两套权重分别在 `go-test-weights.json` 和 `go-integration-weights.json` 中。每个包的 `focus_groups` 由若干互斥的顶层测试名清单组成，每组用精确的 `-run` 表达式执行。另有一组用 `-skip` 排除全部已列名称，自动接收新增和改名的测试。子测试跟随父项。各组与其余整包按历史耗时从重到轻分配到当前最轻的分片。新包按 1 秒估算，零耗时包按数量分散。

单元整包继续用 `make test-unit-packages`，拆包用相同的 `go test -json -tags=unit` 加分组参数。嵌套收款模块的 `test-collection` 在第 0 片执行一次。各单元分片检查包结束事件，对拆分包另外用 `go test -list` 枚举当前顶层 Test、Fuzz 和 Example，核对本片应执行的清单。

每个集成分片都有独立的 PostgreSQL、Redis、Docker testcontainers 和本机 redis-server，`GOFLAGS=-p=1` 保持片内串行。集成使用与 `make test-integration` 相同的 `-tags=integration -timeout=30m` 及 CI 的 `-json -count=1`。本地不指定分片仍运行原 Make 目标。两项 Compose 环境检查在第 0 片各执行一次。

本机 Redis 由 `install_redis.py` 从固定 digest 的官方 Redis 7 Alpine 镜像提取预编译程序、musl 和共享库，不使用 apt，也不现场编译。集成分片复用已拉取的同一服务镜像；单元分片缺少镜像时拉取一次。提取容器从不启动，使用 `--network none`，完成或失败都会移除容器及其匿名卷。测试仍启动可直接 Kill/Wait 的宿主机 Redis 进程，各自使用隔离 Unix socket。更新镜像时同步修改 helper 与服务的 digest。

集成测试的每个拆分包由第一个具名组执行一次 `go test -list`，避免其余组重复初始化数据库。汇总重新计算分配，核对六片的清单、命令、包完成事件、各组用例归属和完整顶层清单。漏片、漏测、重复或错误归片都会失败。只重跑失败 job 时，汇总取同一 run 和 SHA 内每片的最近一次工件，并记录实际 attempt。新失败不会回退到旧成功。

缓存按 OS、架构、go.mod/go.sum、suite/分片与源码 SHA 分隔，按同一依赖和分片前缀恢复最近的编译缓存；各分片不竞争同一写入 key。相同 key 的成功重跑可直接命中。分片缓存未命中时，使用与 setup-go 相同的绝对路径和键格式，按当前 Go 版本/runner 镜像回退读取 production 已有的共享缓存（先匹配 go.sum，再匹配版本前缀），只向分片 key 写入；避免新 PR 因无法读取其他 PR 的专属缓存而完全冷启动。独立 runner 会增加总资源和冷启动开销；这里不变更 Runner 账户配额，也不使用生产服务器编译。

集成的缓存先恢复本分片，未命中时依次尝试原第 2 片和单片集成缓存，最后用上述 setup-go 回退路径。只有新的分片 key 会被写入。耗时工件保留 14 天：单元沿用 `go-unit-<shard>-<attempt>`；集成使用 `go-integration-shard-<shard>-<attempt>`，并保留原名 `go-integration-<attempt>` 的汇总工件：

- `*.jsonl`：原始 `go test -json` 事件流，可直接使用 jq；make 命令回显等非 JSON 文本保留在 `.log` 中。
- `*.log`：还原的测试输出；编译器 stderr 另见 Actions 日志。
- `timings.json`、`summary.md`：命令墙钟时间、退出码、package / case 最慢 30 项、pass/fail/skip 计数。
- `shards.json`：单元五片包列表；集成包含当前完整包清单及十二片分配。汇总工件保留原 `integration.jsonl`、`integration.log`、`timings.json` 和 `summary.md`。原始流按片拼接，拆分包每组各有一条包完成事件；每次命令墙钟时间独立记录，不将并行命令耗时相加当作 CI 墙钟。

[Go JSON 事件](https://pkg.go.dev/cmd/test2json)中的 Elapsed 不包含编译和 runner 排队；命中测试缓存时可能回放之前的耗时，嵌套/并行用例也不能直接累加。对比 Actions 的排队时间、每组最慢的 job/step 墙钟、汇总时间及缓存命中情况，再评估实际加速。

## Go 测试分片的 10 分钟预算

**每次新增、移植或修改测试，都要检查受影响的 `unit-test` 和 `integration-shard`。每组最慢的分片必须在 600 秒内成功完成。** 按 Actions 的 `completed_at - started_at` 统计整片，包含准备环境、恢复缓存、编译、启动测试服务、执行测试、上传工件和收尾。另记 runner 排队、汇总耗时和首片启动至末片结束的时间。

1. 按 build tag 确认归属。用最近可比的完整运行、`shards.json` 和 `timings.json` 更新权重。同一测试进入两组时分别评估。新增或改名的测试先测量，缺历史时按相近慢用例保守估算，并计入编译、数据库初始化和清理成本。
2. **预计或实测有超出 600 秒的风险时，必须在同次改动中给受影响的矩阵至少增加 1 片，重新分配并复算。** 同步修改工作流矩阵、集成片数常量（若涉及集成）、权重和回归用例。若单个测试或固定开销就超预算，先拆分测试或降低重复开销，保留断言和隔离。
3. 在候选 SHA 上核对各片成功、覆盖完整和最慢耗时。记录 run、缓存状态和超预算原因，检查冷、热缓存的差异。保留超时样本，修正后复测。禁止通过超时截断、跳测或只选最快的重跑样本达标。

### 5 + 12 的估算依据

[49776074321](https://github.com/ywlcode/sub2api/actions/runs/49776074321) 全部成功，但集成第 8 片整片 601 秒，第 1 片 598 秒。第 8 片两项报表分别运行 103、48 秒；第 1 片的数据库测试组为 256 秒。拆开报表测试，把原数据库组按权重分为两组，共增加两片。每个分包的新增测试继续由补集接收，汇总校验仍要求所有分片和顶层测试完整。

### 原 5 + 10 的估算依据

2026-12-16 [49772311491](https://github.com/ywlcode/sub2api/actions/runs/49772311491) 的单元最慢 586 秒，集成第 0、4、5 片分别 733、674、602 秒（含失败样本）。单元增加一片分担整包；集成把 `repository` 补集里合计约 153 秒的 38 项移入新的具名组，按实测耗时的 1.3 倍估重。分配依据包含各片的编译与数据库启动开销；增加并行度避免把整包与慢组堆在同一个 runner。测试目标、片内串行和完整性校验不变。下方保留原矩阵的估算来源。

### 原 4 + 6 的估算依据

2026-12-12 至 14 日（UTC）原来的 4 + 3 矩阵共采集六轮、42 个成功分片。最近一轮单元四片用时 13:44、11:49、4:22 和 4:34，集成三片用时 11:25、11:50 和 15:35。数据来自 [49326708867](https://github.com/ywlcode/sub2api/actions/runs/49326708867)、[49270944526](https://github.com/ywlcode/sub2api/actions/runs/49270944526)、[49095206842](https://github.com/ywlcode/sub2api/actions/runs/49095206842)、[49080140999](https://github.com/ywlcode/sub2api/actions/runs/49080140999)、[49006714619](https://github.com/ywlcode/sub2api/actions/runs/49006714619)、[48964363358](https://github.com/ywlcode/sub2api/actions/runs/48964363358)。

测试步骤外开销最高 73 秒，按 75 秒留量。测试步骤内重复的编译、链接、枚举及初始化暂估 60 秒。按旧分片六轮中测试步骤最高耗时减 60 秒，单元、集成分别有 1,718 和 2,554 秒可分配。每片可分配 `600 - 75 - 60 = 465` 秒，向上取整分别为 4 和 6 片。用 2026-11-30 本地完整记录中包和顶层用例的相对耗时分摊各旧片的工作量，优先将最慢用例放入具名组，给补集留出相近的时间。以实际 Actions 结果修正权重和重复开销。
