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
