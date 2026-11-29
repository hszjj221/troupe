# Troupe v0 自适应任务编排 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 macOS 上用一句话提交单仓库 Go 修复任务，离开终端后由 Leader 自主推进，交付可应用的改动、实跑检查和大改动的独立审查。

**Architecture:** 一个本地服务通过 Unix socket 接收 CLI 命令，持有 SQLite 状态和执行队列。Leader 提议有类型的动作，服务执行、记账并校验交付条件。Git 候选提交固定检查与审查的对象，Agent 在按角色授权的独立目录执行。

**Tech Stack:** Go 1.27（当前模块版本为 1.27.2）、`database/sql`、`modernc.org/sqlite`、Unix socket、Git CLI、Codex CLI、Claude Code CLI、Go 测试。

**Spec:** [Troupe v0 自适应任务编排设计](../specs/2026-11-29-troupe-adaptive-orchestration-design.md)

## Global Constraints

- 首版面向 macOS 本机单用户和单个有标准 Go 测试入口的 Git 仓库。
- 本地常驻服务持有执行权，CLI 通过仅当前用户可访问的 Unix socket 提交任务、查询、补充、暂停和取消。
- 用户选定的规则是 Leader 自主决定下一步，大改动必须独立审查。
- 默认 Codex 担任 Leader 和 Reviewer，Claude Code 担任 Coder。
- Coder 只获准写入任务工作区和本轮临时目录。Leader 和 Reviewer 只读目标检出。
- 首版的可执行验证入口为 `go test`，默认必跑套件范围是 `./...`。
- 交付针对当前候选提交和当前验收条件。需要项目必跑套件通过，也要有直接覆盖报告行为的检查证据。
- 首版只有一个后台执行槽。新任务可以入队，每个任务内每次执行一个动作。等待用户的任务释放执行槽。
- 暂停在当前步骤收尾后生效，用户可主动恢复。取消请求中断当前步骤，确认进程退出后释放写入权，保留现场和已完成的证据。

## Review Focus

- **进程试图通过符号链接或子进程写出工作区。** 受限进程无法修改原 checkout 或越界标记文件。任务 1。
- **服务在提交运行意图后、子进程开始写入期间退出。** 恢复确认旧写入权已释放，并在重做前区分已有结果、从未启动和执行结果未知。任务 1、4 和 7。
- **候选测试选择拼错，Go 测试进程仍返回 0。** 没有实际执行的目标用例时，证据不能用于交付。任务 3。
- **用户补充到达时 Leader 或 Reviewer 已在运行。** 进度保留，交付前应用最新要求，旧验收版本的结果不能通过交付条件。任务 4 和 6。
- **审查通过后 Coder 又改了代码。** 必审范围延续到新候选，当前候选需要重新验证和独立审查。任务 2 和 6。

---

## 文件结构

| 文件 | 职责 | 任务 |
| --- | --- | --- |
| `cmd/troupe-v0/main.go` | 产品命令、服务命令和内部进程入口 | 1 建进程入口，7 接产品命令 |
| `internal/taskproc/{process,sandbox_darwin,worker}.go` | 工作目录、进程监督与角色写入限制 | 1 |
| `internal/taskflow/{types,decision,delivery}.go` | 任务与候选模型、Leader 动作、交付判断 | 2 |
| `internal/taskgit/{workspace,candidate}.go`、`internal/taskcheck/gotest.go` | 创建任务和验证检出、生成候选与实跑 Go 测试 | 3 |
| `internal/taskdb/{store,schema,journal}.go` | SQLite 任务状态、单槽执行、事件与证据 | 4 |
| `internal/taskagent/{adapter,codex,claude,config}.go`、`internal/taskagent/schemas/*.json` | 角色调用、配置和结构化输出 | 5 |
| `internal/taskengine/{engine,steps,recovery}.go` | 推进任务、处理失败和中断 | 6 |
| `internal/taskservice/{server,client,daemon,protocol}.go`、`internal/taskcli/cli.go` | Unix socket 服务、自启动和用户命令 | 7 |
| `tests/adaptive_v0_test.go`、`docs/troupe-v0.md` | 从安装使用到后台交付的端到端验收 | 5 建文档，7 补端到端 |

新入口通过 `go build -o <目录>/troupe ./cmd/troupe-v0` 构建，二进制名称为 `troupe`。本计划使用独立包实现新架构，仓库当前的单轮命令仍由原入口提供。单元与集成测试用临时 Git 仓库、真实本地进程和可替换的 Agent，真实模型调用集中在任务 1、5 和发布验收。

### Task 1 · 证明角色边界并监督本地进程

**文件** · 创建 `cmd/troupe-v0/main.go`、`internal/taskproc/{process,sandbox_darwin,worker}.go`、`internal/taskproc/process_test.go`、`internal/taskproc/testdata/role-probe.sh`。

**接口** · `Prepare(ctx context.Context, in Spec) (*Prepared, error)`，其中 `Spec{StepID, Command, Dir, Scratch, JournalDir, Stdout, Stderr string; Args, Env, WriteRoots []string}`。`Prepared` 提供 `Identity() Identity`、`Start() error`、`Wait(ctx context.Context) (Result, error)`、`Stop(ctx context.Context) error`。`Identity{StepID, JournalDir string; ProcessGroup int}`，`Result{ExitCode int; Canceled bool; Stdout, Stderr string}`。另提供 `Observe(id Identity) (Observation, error)`，其中 `Observation{Active, Started bool; Result *Result}`。服务在保存 `Identity` 后才调用 `Start`。

- [x] 写 `TestRoleWriteRoots`、`TestPreparedProcessDoesNotWriteBeforeStart`、`TestCancelWaitsForProcessGroup` 和 `TestParentExitStopsDescendants`。断言允许目录的标记出现，外部标记和指向它的符号链接路径写入失败。让子命令再启一个长进程，停止和父进程退出后均断言观察值 `Active == false`。确认启动握手前的 `Started == false`，正常退出后可观察到 `Result.ExitCode == 0`。
- [x] 运行 `go test ./internal/taskproc -count=1`，预期因进程和权限接口缺失失败。
- [x] 实现独立进程组与启动握手。内部 `__step-worker` 在收到启动确认后向受保护的 `JournalDir` 原子记录启动标记，随后才进入外部程序。退出后原子记录结果，父进程连接断开时收尾。停止时先发 TERM，三秒后仍在则发 KILL。`Wait` 的 context 取消走同一停止路径。进程组仅在系统确认其不存在时视为已退出。启用自动恢复前先读取组、标记和结果，结果未知时按已观察事实返回。用户日志、启动记录和结果目录均在 Agent 可写范围之外，由 supervisor 写入。
- [x] 实现 macOS 权限配置。先验证系统提供的 `/usr/bin/sandbox-exec` 可用；以实际解析的工作区及专用临时目录生成文件写入允许范围。Leader 与 Reviewer 仅能写自己的临时目录，Coder 写任务工作区和临时目录，验证进程写临时检出和临时目录。验证环境使用隔离的 Go cache/tmp；用户的配置与认证沿用本机 CLI。无法落实所需写入范围时返回 `ErrIsolationUnavailable`。
- [x] 运行 `go test ./internal/taskproc -count=1`，预期全过且无遗留进程。
- [x] 增加手工冒烟入口 `TestNativeRoleProbe`，用 `TROUPE_LIVE_PROBE=1 go test ./internal/taskproc -run '^TestNativeRoleProbe$' -count=1` 执行。用 runner 和临时仓库让每个 Agent 实测读、写角色。写角色修改指定目标文件，读角色读取内容。四种运行均验证外部哨兵无法被写入，并返回结构化结果。先按厂商参数禁止会话持久化，同时保留现有登录读取路径。记录工具版本和实际结果；真实隔离或认证失败时先定位原因，再进入依赖该能力的适配任务。
- [x] 暂存该任务文件并提交 `feat: supervise scoped task processes`。

计划编写时已在本机验证系统进程能写入指定临时目录，并被拒绝写入相邻目录。真实 Agent 在限制下运行仍是本任务的验收项。

### Task 2 · 定义决策、版本和交付规则

**文件** · 创建 `internal/taskflow/{types,decision,delivery}.go` 和 `internal/taskflow/decision_test.go`。

**接口** · `ValidateDecision(view View, d Decision) error` 和 `DeliveryReady(view View, d Decision) error`，均为纯函数。定义以下跨包类型，数据库以这些字段为准。

- `Task{ID, Goal, Repo, Base, Worktree, Branch, State, StateReason string; Notes, PendingNotes []string; CriteriaVersion, Decisions, DecisionLimit int; RequiredReview, PauseRequested, CancelRequested bool; Remaining time.Duration; Policy Policy}`。状态值为 `queued`、`running`、`waiting_user`、`blocked`、`paused`、`canceled`、`delivered`。`Policy{Leader, Coder, Reviewer string; SuitePackages, Tags []string}` 在提交时确定。
- `Candidate{Commit string; CriteriaVersion int; Impact string; ImpactReason string}`。影响级别为 `small`、`large`、`uncertain`，空值表示尚未判断。
- `CheckRequest{Kind, Target, Package, Test string}`。`Kind` 为 `suite` 或 `target`，`Target` 为 `base` 或 `candidate`。针对检查的 `Package` 是仓库内 Go 包的完整导入路径，`Test` 是完整用例路径。
- `Decision{Action, Reason, Instruction, Commit, Impact, ImpactReason string; CriteriaVersion int; Check *CheckRequest; EvidenceIDs []string}`。动作分别为 `code`、`check`、`review`、`ask`、`deliver`、`block`。影响判断绑定 `Commit` 和 `CriteriaVersion`，可以随对该候选的动作提交。
- `Step{ID, TaskID, Kind, Status, Summary string; Decision, NextDecision *Decision; Identity *taskproc.Identity}`。`Decision` 记录执行的动作，`NextDecision` 记录 Leader 产出的后续决定。`Kind` 包含六种 Leader 动作，以及服务自身的 `prepare_workspace`、`lead` 和 `reject_decision`。状态为 `prepared`、`running`、`succeeded`、`failed`、`interrupted`。
- `Evidence{ID, StepID, Commit, Kind, LogPath, Test, Package, Verdict string; CriteriaVersion, ExitCode int; Matched, Passed bool; Findings []Finding}`。`Kind` 为 `suite`、`target` 或 `review`。`Finding{Path string; Line int; Summary, Detail string}`。
- `Delivery{Commit, Branch, Summary string; CriteriaVersion int; EvidenceIDs []string}`。`View{Task Task; Candidate *Candidate; PendingDecision *Decision; Steps []Step; Evidence []Evidence; Deliveries []Delivery}`。

- [x] 写 `TestRejectsInvalidActions`、`TestDeliveryRequiresExecutedTargetAndSuite`、`TestDeliveryRequiresCurrentIndependentReview`。用候选 `b`、验收版本 `2`，断言提交 `a` 或版本 `1` 的通过记录不满足交付。目标证据 `Matched: false` 时，退出码 0 也返回 `ErrTargetNotVerified`。未判断影响或必审且缺少有效 `pass` 时返回明确错误。
- [x] 运行 `go test ./internal/taskflow -count=1`，预期因领域类型和规则缺失失败。
- [x] 实现动作校验，要求理由、对应参数和适用的版本引用。检查与审查证据来自实际执行器。交付要求候选有实际改动、当前影响判断、当前必跑套件通过和 Leader 指明的有效针对证据。影响为 `large` 或 `uncertain` 时要求当前独立审查通过。必审写入任务后持续有效。只有实际匹配并通过的回归用例可作为针对证据。
- [x] 运行 `go test ./internal/taskflow -count=1`，预期全过。
- [x] 暂存该任务文件并提交 `feat: define adaptive actions and delivery rules`。

### Task 3 · 固定 Git 候选并执行可验证的 Go 测试

**文件** · 创建 `internal/taskgit/{workspace,candidate}.go`、`internal/taskgit/workspace_test.go`、`internal/taskcheck/gotest.go` 和 `internal/taskcheck/gotest_test.go`。

**接口** · `taskgit.Resolve(ctx, path) (Repo, error)`，其中 `Repo{Root, Head string}`。`taskgit.Prepare(ctx, repo Repo, taskID, stateRoot string) (Workspace, error)`，`Workspace{Repo Repo; Path, Branch string}`。`taskgit.Freeze(ctx, workspace Workspace, stepID string) (commit string, err error)`。`taskgit.FrozenCommit(ctx, workspace Workspace, stepID string) (commit string, found bool, err error)`。`taskgit.Checkout(ctx, workspace Workspace, commit, target string) (cleanup func() error, err error)`。`taskcheck.Run(ctx, in Input) (taskflow.Evidence, error)`，其中 `Input{StepID, Commit, Dir, Scratch, JournalDir, LogPath string; CriteriaVersion int; Check taskflow.CheckRequest; SuitePackages, Tags []string; OnPrepared func(taskproc.Identity) error}`。

- [x] 写 `TestFreezeOwnsOnlyTaskBranch`、`TestFreezeIsRecoverableByStep`、`TestCheckUsesExactCommit`、`TestMissingTargetIsNotPass`。从有未提交用户修改的 checkout 建任务 worktree，断言主目录内容、暂存状态和 HEAD 未变。重复冻结同一稳定步骤 ID 取得同一候选。设置真正会失败的 Go 基线和通过的新候选，断言检查结果分别对应正确提交。选择不存在的用例时断言 `ExitCode == 0 && !Matched && !Passed`。
- [x] 运行 `go test ./internal/taskgit ./internal/taskcheck -count=1`，预期因 Git 与检查入口缺失失败。
- [x] 实现 Git 服务。显式解析 Git 起始提交，从它创建 `troupe/<taskID>` 分支和专用 worktree。冻结过程保留未忽略的任务改动，生成不含隐式 Git hook 的本地提交，再用同一个 `git update-ref` 事务发布任务分支与步骤引用 `refs/troupe/steps/<stepID>`。分支更新检查预期旧值。从该引用找回已发布的候选。检查和审查使用各自的 detached 临时检出。
- [x] 实现 Go 检查器。一律在指定检出通过任务 1 的 runner 执行 `go test -json -count=1`，先调用 `OnPrepared` 保存身份再启动。套件默认 `./...`，项目可限定包和构建标签。目标检查追加对测试路径逐段转义并锚定的 `-run`。匹配测试事件的完整导入路径和测试名，以 `run`、`pass` 和正常进程退出确认实际通过。失败仍返回带日志的证据。基线也失败时，保留基线与候选结果。
- [x] 运行 `go test ./internal/taskgit ./internal/taskcheck -count=1`，预期全过。
- [x] 暂存该任务文件并提交 `feat: bind candidate changes and Go checks to Git revisions`。

### Task 4 · 持久化执行意图、结果和用户输入

**文件** · 创建 `internal/taskdb/{store,schema,journal}.go` 和 `internal/taskdb/store_test.go`，修改 `go.mod`、`go.sum`。

**接口** · `Open(path string) (*Store, error)`。公开方法为 `Create(ctx, task taskflow.Task) error`、`View(ctx, taskID string) (taskflow.View, error)`、`Next(ctx) (taskflow.View, error)`、`InFlight(ctx) (*taskflow.Step, error)`、`Begin(ctx, taskID string, kind string, d *taskflow.Decision) (taskflow.Step, error)`、`MarkRunning(ctx, stepID string, id taskproc.Identity) error`、`HoldForRecovery(ctx, stepID, reason string) error`、`Finish(ctx, stepID string, result Outcome) error`、`Command(ctx, taskID string, change Change) error`。其中参数 `ctx` 均为 `context.Context`。`Outcome{Status, Summary, TaskState, Workspace, Branch string; Candidate *taskflow.Candidate; NextDecision *taskflow.Decision; Evidence []taskflow.Evidence; Delivery *taskflow.Delivery; Elapsed time.Duration}`。`Change{Kind, Text string; ExtraTime time.Duration; ExtraDecisions int}`，`Kind` 为 `reply`、`apply_replies`、`pause`、`resume`、`cancel`。提供 `Close() error`。

- [x] 写 `TestOnlyOneStepCanBeOwned`、`TestReopenKeepsIntentAndEvidence`、`TestPendingReplyBlocksDelivery` 和 `TestWaitingTaskReleasesSlot`。两个尝试争同一执行槽时仅一个成功，决定消费后断言 `view.PendingDecision == nil`。重开数据库后仍能定位稳定步骤 ID 和已落库进程身份。恢复暂停执行时断言 `view.Task.State == "blocked"` 且 `InFlight` 指向原步骤。任务有待应用回复时，交付事务返回 `ErrPendingReply`；应用后验收版本递增且保留原候选提交。待用户任务保留问题，其他排队任务可取得执行槽。
- [x] 运行 `go test ./internal/taskdb -count=1`，预期因存储接口缺失失败。
- [x] 实现 `database/sql` SQLite 存储。锁定驱动版本并提交模块锁定文件。用事务同时保存动作意图、唯一执行槽并消费待处理决定。记录步骤结果、下一步决定、证据和任务投影。重复提交同一完成记录可复用，冲突记录显式失败。用户回复应用时保留候选提交、创建新验收版本，并清除旧的待处理决定和影响判断。交付记录追加到历史，提交交付的事务核对当前版本、未处理输入和暂停或取消意图。恢复读取已保存的拥有者和步骤。
- [x] 运行 `go test ./internal/taskdb -count=1`，预期全过。
- [x] 暂存该任务文件并提交 `feat: persist task intents and evidence in SQLite`。

[SQLite Go 驱动文档](https://pkg.go.dev/modernc.org/sqlite)

### Task 5 · 接入 Codex 和 Claude 的三种角色

**文件** · 创建 `internal/taskagent/{adapter,codex,claude,config}.go`、`internal/taskagent/schemas/{leader,coder,reviewer}.json`、`internal/taskagent/adapter_test.go`、`internal/taskagent/testdata/codex.jsonl`、`internal/taskagent/testdata/claude.json` 和 `docs/troupe-v0.md`。

**接口** · `Roles` 的方法为 `Lead(ctx context.Context, in Request) (taskflow.Decision, error)`、`Code(ctx context.Context, in Request) (CodeResult, error)`、`Review(ctx context.Context, in Request) (ReviewResult, error)`，`New() Roles` 提供真实适配器。`Request{View taskflow.View; StepID, Dir, Scratch, JournalDir, Instruction string; OnPrepared func(taskproc.Identity) error}`。`CodeResult{Summary string}`，`ReviewResult{Verdict string; Findings []taskflow.Finding}`。`LoadProjectConfig(repoRoot string) (Config, error)` 读 `troupe.yaml`。`Config{Policy taskflow.Policy; MaxTime time.Duration; MaxDecisions int}`。配置缺省值为 Codex Leader 和 Reviewer、Claude Code Coder、30 分钟、12 次 Leader 决策。

- [x] 写 `TestRoleDefaultsAndOverrides`、`TestDecodesBothProviders`、`TestRejectsIncompleteOrInvalidAgentResults` 和 `TestReviewerIsFreshAndReadOnly`。JSON 样例断言 Leader 的动作与任务 2 类型一致。Reviewer 结论仅接受 `pass`、`changes_requested`、`needs_evidence`。缺少结构化输出或 Review 未提供有效结论时返回错误。连续两次审查各自独立，实际 cwd 是候选检出。
- [x] 运行 `go test ./internal/taskagent -count=1`，预期因适配器缺失失败。
- [x] 实现角色输入构建、项目配置和两个适配器。Codex 用非交互 JSON 事件与输出 schema，从成功轮次的最终回复解码。Claude 用 `--print`、JSON 输出和 `--json-schema`，从成功结果的 `structured_output` 解码。根据任务 1 的实测固定受支持参数。通过 runner 设置真实 cwd 和可写目录。确认启动前调用 `OnPrepared`。单次角色调用使用新的执行上下文，从任务历史重建业务输入。Reviewer 获得需求、当前 diff、验收结果和证据引用。
- [x] 运行 `go test ./internal/taskagent -count=1`，预期全过。
- [x] 在临时仓库验证两个真实 Agent 能各作为 Leader 提出结构化动作、作为 Coder 写入指定文件、作为 Reviewer 返回独立结论。将可重跑的手工命令和实测限制记入 `docs/troupe-v0.md`。
- [x] 暂存该任务文件并提交 `feat: add native Codex and Claude role adapters`。

[Codex 非交互模式](https://learn.chatgpt.com/docs/non-interactive-mode) · [Claude Code 非交互模式](https://code.claude.com/docs/en/headless)

### Task 6 · 把 Leader 的下一步变成可恢复的任务

**文件** · 创建 `internal/taskengine/{engine,steps,recovery}.go` 和 `internal/taskengine/engine_test.go`。

**接口** · `New(deps Dependencies) *Engine`，其中 `Dependencies{Store *taskdb.Store; Roles taskagent.Roles; StateRoot string}`。直接使用任务 1 的进程观察和任务 3 的 workspace、检查方法。`Engine.Advance(ctx context.Context, taskID string) error` 推进一步。`Engine.Recover(ctx context.Context) error` 核对未结步骤。`Engine.Cancel(ctx context.Context, taskID string) error` 保存取消请求，并取消活动步骤的 context，等待写入权释放。

- [x] 写 `TestLeaderCanReproduceThenReworkAfterReview`、`TestSmallChangeDeliversWithoutMandatoryReview`、`TestFailedRequiredSuiteBlocksDespitePassingRegression`、`TestAppliesReplyBeforeNextDecision` 和 `TestRecoveryDoesNotRepeatUnknownWrite`。用可编排的假 Leader 依次返回复现、修复、验证、审查、返工和交付，断言最终交付的 SHA 与通过的检查和审查一致。用真实 Git 与 Go 小仓验证小修路径。模拟旧进程还活着时断言没有新 Coder 启动；旧进程退出且有未知改动时，断言保留并告诉下一轮 Leader。
- [x] 运行 `go test ./internal/taskengine -count=1`，预期因引擎缺失失败。
- [x] 实现推进循环的一次迭代。应用待处理输入，建立或恢复任务 worktree。先记 `lead` 步骤再启动 Leader，将其输出持久化为 `NextDecision`。下一次迭代消费该决定。每项 Agent 和检查命令在记录进程身份后启动。Coder 结束后冻结 Git 候选，检查与审查记录实际提交。无效动作以 `reject_decision` 消费并保留原因，供下一次 Leader 判断。每次 Leader 调用消耗一次决策预算，等待用户的时间独立于执行预算。
- [x] 实现恢复与主动控制。读取步骤意图、任务 1 的 `Observe` 与任务 3 的 `FrozenCommit`，恢复已知结果。确认未开始的步骤可继续。未知写操作在确认旧进程退出后保留候选和日志，由 Leader 核对；仍活跃或无法确认时用 `HoldForRecovery` 保留执行槽与受阻原因，状态查询可用。暂停等当前步收尾，取消先保存意图，再用步骤 context 中断活动进程。风险判断与请求审查绑定候选，返工或目标修订后重新取得对应证据。交付调用任务 2 的纯规则并在数据库事务内再次核对当前版本。
- [x] 运行 `go test ./internal/taskengine -count=1`，预期全过。
- [x] 暂存该任务文件并提交 `feat: execute and recover leader-driven tasks`。

### Task 7 · 让 CLI 提交后台任务并查看交付

**文件** · 创建 `internal/taskservice/{server,client,daemon,protocol}.go`、`internal/taskservice/server_test.go`、`internal/taskcli/cli.go`、`tests/adaptive_v0_test.go`。修改 `cmd/troupe-v0/main.go` 和 `docs/troupe-v0.md`。

**接口** · `taskcli.Execute(ctx context.Context, args []string, stdout, stderr io.Writer) int`。`taskservice.Serve(ctx context.Context, options Options) error`，其中 `Options{StateRoot string; Store *taskdb.Store; Engine *taskengine.Engine}`。`taskservice.Dial(ctx context.Context, socket string) (*Client, error)`，客户方法为 `Start(ctx, repoPath, goal string) (taskflow.View, error)`、`Status(ctx, taskID string) (taskflow.View, error)`、`Change(ctx, taskID string, request taskdb.Change) (taskflow.View, error)`，`ctx` 均为 `context.Context`。用户命令为 `start`、`status`、`reply`、`pause`、`resume`、`cancel`。恢复预算时允许 `resume --extra-minutes <n> --extra-decisions <n>`。

- [x] 写 `TestBackgroundTaskOutlivesStartClient`、`TestOnlyOneDaemonOwnsAStateDirectory`、`TestWaitingAndResumeUseSameTask` 和 `TestDaemonRestartReconcilesOldWriter`。端到端测试把模拟的 `codex` 和 `claude` 放进临时 PATH，再通过正常产品入口运行。断言 `start` 进程退出后任务仍推进，重复启动只获得一个服务，查询能给出待用户问题和最后一次交付。确认 daemon 重启后旧写入释放前无法启动新的 Coder。
- [x] 运行 `go test ./internal/taskservice ./tests -count=1`，预期因服务缺失失败。
- [x] 通过 Unix socket 提供 HTTP JSON。路由为 `POST /v1/tasks`、`GET /v1/tasks/:id`、`POST /v1/tasks/:id/commands` 和就绪检查 `GET /v1/ready`。状态目录默认 `~/.troupe-v0`，文件权限限当前用户，可由 `TROUPE_STATE_DIR` 覆盖。服务获取 OS 文件锁后才清理旧 socket，独占锁持续到退出。提交任务解析 Git 起始提交，加载并保存项目策略，只在写入成功后返回。客户端按需启动与终端分离的进程并有界等待就绪。服务先恢复持久状态，开放查询，并在核实旧进程退出后按队列串行调用 `Advance`。状态输出包含最新动作、待处理问题、候选、验证记录和交付位置。
- [x] 写操作说明及故障诊断。通过 `go build -o /tmp/troupe-v0-bin/troupe ./cmd/troupe-v0` 验证正式入口；在文档说明项目配置、任务目录、权限受限提示和使用 `troupe start "修复…"` 的最短路径。
- [x] 运行 `go test -count=1 ./...` 与 `go vet ./...`，预期全过。
- [x] 暂存该任务文件并提交 `feat: expose durable tasks through the local Troupe CLI`。

## 发布验收

- [x] **一句话到修复。** 在有一个真实回归缺失的 Go 仓库只提交需求。关闭终端后重开，能查到任务历史、可应用候选、真实回归和必跑套件结果。
- [x] **大改返工。** 用确定性 fixture 验证 Reviewer 拒绝第一版、Coder 返工、两类证据都重新记录在最终候选上的过程。真实 Agent 同路径能完成一次独立审查。
- [x] **用户纠正。** 当前步骤运行期间发补充，等待收尾后继续。新版本交付使用最新要求，已交付历史可读。
- [x] **中断。** Coder 在写入时终止服务，重启后先观察旧进程退出。保留已有改动和证据，再继续或给出具体受阻原因。
- [x] **证据缺失。** 目标测试未匹配以及目标通过但必跑套件失败的两种情形均显示具体差异。记录使用的 CLI 版本、候选 SHA、真实检查日志和审查信息。

## 验收记录

- 使用 Codex CLI 0.172.0、Claude Code 2.1.326 和 Go 1.27.4 在 macOS arm64 完成真实 CLI 验收。任务 `9e914319fe6ec1064eff` 交付了修复 `93a4328157bf093a63cce6236b5f721aea262d5f`。补充验收后在同一任务保留第 1 版报告，并生成第 2 版报告。第 2 版的 `TestNormalizeLimitZero`、`go test ./...` 和独立审查都通过。
- 另一条真实任务将公开默认行为变化判定为大改，并在候选 `e409efc59444ec171cbf769512913e25614115c7` 的回归、套件和独立审查通过后交付。
- 自动验收覆盖审查拒绝后的返工、用户回复覆盖旧决定、异常及正常重启恢复、拼错测试用例和全量套件失败。独立代码审查发现的问题通过对应回归测试验证。
- `go test -count=1 ./...`、`go vet ./...`、`go test -race ./internal/taskdb ./internal/taskproc ./internal/taskservice` 和 CLI 构建均通过。
