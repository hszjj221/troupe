# Troupe v0

Troupe 在 macOS 上后台推进单个 Git 仓库里的 Go 修复任务。默认由 Codex 选择下一步，Claude Code 修改代码，Codex 独立审查需要审查的候选。

## 安装

本机需要 Go、Git、已登录的 Codex 和 Claude Code，以及系统提供的 `/usr/bin/sandbox-exec`。构建后将二进制所在目录加入 PATH。

```sh
go build -o /tmp/troupe-v0-bin/troupe ./cmd/troupe-v0
```

## 角色验证

以下测试使用本机 Agent 登录，并触发真实模型调用。在临时仓库中测试两套 Agent 的只读、写入和结构化结果，再让两套 Agent 各执行一次 Leader、Coder 和 Reviewer。

```sh
TROUPE_LIVE_PROBE=1 go test ./internal/taskproc -run '^TestNativeRoleProbe$' -count=1 -v
TROUPE_LIVE_PROBE=1 go test ./internal/taskagent -run '^TestNativeRoles$' -count=1 -v
```

已验证 Codex CLI 0.172.0、Claude Code 2.1.326、Go 1.27.4 和 macOS arm64。Claude 采用原登录环境和专用临时目录。Codex 使用专用运行目录，沿用环境提供的 API 凭据或通过只读链接读取现有 `auth.json`。仅在系统钥匙串保存 Codex 登录的配置尚未验证。

## 提交和查看任务

在目标仓库执行以下命令。提交时会记录当前 Git 提交。任务工作区和交付分支由后台服务建立。

```sh
troupe start "修复空配置启动时的崩溃"
troupe status <任务ID>
troupe reply <任务ID> "空文件应使用默认值"
troupe pause <任务ID>
troupe resume <任务ID>
troupe resume --extra-minutes 10 --extra-decisions 4 <任务ID>
troupe cancel <任务ID>
```

命令支持 `--json`，放在任务 ID 或需求前面。可用 `troupe start --repo <路径> <需求>` 从其他目录提交任务。提交返回后可断开终端。后续 `status` 会连接后台服务，必要时启动它并触发恢复。

交付报告提供 Git 分支 `troupe/<任务ID>`、候选提交和验收证据。先在目标仓库检查 `git show <候选提交>`。候选分支可能有多次返工提交，应用改动时可按分支或基线到候选的差异选择合适的 Git 操作。Troupe 创建工作区时会禁用 Git hooks。依赖 checkout hook 的项目需要事先准备相应产物。

## 项目配置

可在目标仓库根目录放置 `troupe.yaml`。每项任务提交时会记录这份配置。

```yaml
roles:
  leader: codex
  coder: claude
  reviewer: codex
suite:
  packages: ["./..."]
  tags: []
budget:
  minutes: 30
  decisions: 12
```

## 状态和故障

- 默认状态目录是 `~/.troupe-v0`，可用 `TROUPE_STATE_DIR` 指定仓库外的私有目录。任务数据库是 `tasks.sqlite`，服务日志在 `daemon.log`，步骤输出在 `steps/<步骤ID>/journal/`。
- `waiting_user` 状态会显示具体问题。补充要求形成新的验收版本，任务会在下一步使用它。
- `blocked` 状态会显示具体原因。检查工具和登录状态、日志路径或预算，按原因处理后恢复。权限错误时可运行上面的角色探针检查当前 CLI 版本和登录方式。
- 上一步进程仍在退出时，可以查询状态。确认旧进程组退出后才恢复队列。运行到一半的 Coder 改动会保存在任务分支，步骤仍显示中断。已保存的 Git 候选和步骤日志可以从状态中找到。已退出步骤的临时检出和 Go 缓存会清理。
- 用例拼错会显示 `no matching test`。Go 包必须位于当前检出。同一提交和验收版本上的重复检查按最近一次结果判断。目标通过、必跑套件失败时，状态会分别显示两项结果及其日志。
