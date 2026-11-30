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

验证使用临时 Git 仓库和模拟 GitHub 返回值；集成分片回归还会用本机 Go 在临时小模块内实际执行三个分片，不需要 Docker 或产品数据库。

## Go 测试并行与耗时报告

后端选择器分别决定 `unit-test` 和 `integration-test`。单元测试用四个 runner，集成测试用三个 `integration-shard` runner；原名 `integration-test` 的 job 只合并并验证三片结果，`test` 仍是后端总检查。复用集成证据要求三个 worker 和汇总 job 全部成功，且源码、helper、权重、worker 和汇总定义一致。手动/tag 与发布分支 push 仍全量；已取消的 workflow 不再排队汇总。

`.github/ci/go_tests.py` 从 `go list -tags=unit ./...` 动态发现全部包，再按 `go-test-weights.json` 的历史耗时从重到轻分配。新包按 1 秒估算并自动纳入；无测试包也保留。权重仅影响分配，不筛选测试。初始权重来自 [2026-11-17 的成功运行](https://github.com/ranxi2001/sub2api/actions/runs/44150112506)，其中 handler 581.520 秒、service 363.216 秒。包内用例尚未进一步拆分，因此单个重包仍可能决定单元测试关键路径。

单元分片仍经过 backend Makefile：`test-unit-packages` 接收包列表，嵌套收款模块的 `test-collection` 在第 0 片执行一次，保留 Go 测试结果缓存。每个集成分片都有自己的 PostgreSQL、Redis、Docker testcontainers 和本机 redis-server；`GOFLAGS=-p=1` 保持片内串行。集成使用与 `make test-integration` 相同的 `-tags=integration -timeout=30m` 及 CI 的 `-json -count=1`；helper 测试对照 Makefile 验证这些参数。本地不指定分片仍运行原 Make 目标。两项 Compose 环境检查在第 0 片各执行一次。

本机 Redis 由 `install_redis.py` 从固定 digest 的官方 Redis 7 Alpine 镜像提取预编译程序、musl 和共享库，不使用 apt，也不现场编译。集成分片复用已拉取的同一服务镜像；单元分片缺少镜像时拉取一次。提取容器从不启动，使用 `--network none`，完成或失败都会移除容器及其匿名卷。测试仍启动可直接 Kill/Wait 的宿主机 Redis 进程，各自使用隔离 Unix socket。更新镜像时同步修改 helper 与服务的 digest。

集成包来自当前提交的 `go list -tags=integration ./...`。除了 `internal/repository`，全部包原样执行；新包默认按 1 秒估算，耗时为零的包也分散编译。[基准 run 46273896732](https://github.com/ywlcode/sub2api/actions/runs/46273896732) 的 160 个包中，repository 单包 718.339 秒。按顶层时间由大至小取能放入一半预算的用例，36 个占 355.58 秒，其余 1,552 个占 355.59 秒。`go-integration-weights.json` 保存包耗时、这 36 个名字及工件摘要。两组使用同一个顶层精确表达式，分别用 `-run` 和 `-skip`；子测试跟随父测试，新增和改名用例自动进入补集。两组各计一次包启动成本，与其他整包按耗时分配后约为 503/503/503 秒，不含 runner 排队、编译或独立枚举的启动时间。

一次 `go test -list` 独立枚举当前 repository 的可运行测试、fuzz 和 example。汇总检查每个整包的完成事件、repository 两组各自的用例归属，并比对顶层结果与枚举清单，漏测、重复、命令失败或分片缺失都会失败。只重跑失败 job 时，汇总取**同一 run 和 SHA** 内每片的最近一次工件，并记录实际 attempt；新失败不会回退到旧成功。

缓存按 OS、架构、go.mod/go.sum、suite/分片与源码 SHA 分隔，按同一依赖和分片前缀恢复最近的编译缓存；各分片不竞争同一写入 key。相同 key 的成功重跑可直接命中。分片缓存未命中时，使用与 setup-go 相同的绝对路径和键格式，按当前 Go 版本/runner 镜像回退读取 production 已有的共享缓存（先匹配 go.sum，再匹配版本前缀），只向分片 key 写入；避免新 PR 因无法读取其他 PR 的专属缓存而完全冷启动。独立 runner 会增加总资源和冷启动开销；这里不变更 Runner 账户配额，也不使用生产服务器编译。

集成的缓存先恢复本分片，再尝试原单片集成缓存，最后用上述 setup-go 回退路径。只有新的分片 key 会被写入。耗时工件保留 14 天：单元沿用 `go-unit-<shard>-<attempt>`；集成新增 `go-integration-shard-<shard>-<attempt>`，并保留原名 `go-integration-<attempt>` 的汇总工件：

- `*.jsonl`：原始 `go test -json` 事件流，可直接使用 jq；make 命令回显等非 JSON 文本保留在 `.log` 中。
- `*.log`：还原的测试输出；编译器 stderr 另见 Actions 日志。
- `timings.json`、`summary.md`：命令墙钟时间、退出码、package / case 最慢 30 项、pass/fail/skip 计数。
- `shards.json`：单元四片包列表；集成包含当前完整包清单及三片分配。汇总工件保留原 `integration.jsonl`、`integration.log`、`timings.json` 和 `summary.md`。原始流按片拼接，repository 有两条包完成事件；每次命令墙钟时间独立记录，不将并行命令耗时相加当作 CI 墙钟。

[Go JSON 事件](https://pkg.go.dev/cmd/test2json)中的 Elapsed 不包含编译和 runner 排队；命中测试缓存时可能回放之前的耗时，嵌套/并行用例也不能直接累加。对比 Actions 的排队时间、三片最慢的 job/step 墙钟、汇总时间及缓存命中情况，再评估实际加速。
