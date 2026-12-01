# slogrouter — Agent 约定

本文件是工程技能（to-tickets / triage / unattended 等）与实现工程师在本仓库的硬约束入口。

## 规格与冻结文件

- 实现的权威规格是 `dev-docs/design.md`；偏离原始需求文档的决策见 `dev-docs/adr/`；术语见 `CONTEXT.md`。
- 工单执行期间以下文件**冻结**，任何工单都不得修改：`AGENTS.md`、`CONTEXT.md`、`dev-docs/design.md`、`dev-docs/adr/*`、`dev-docs/agents/*`、`go.mod` 的 module path 与依赖清单。
- 发现规格缺口、矛盾，或需要 go.mod 之外的依赖：写进工单评论、把工单置回 `ready-for-agent`，然后停下报告；不要擅自改规格。

## 分支

- 长期分支 `main`（发布点）+ `develop`（集成分支），两者均启用分支保护：要求 PR 且 CI 检查通过，禁止直推与 force push。
- 开发一律从 `develop` 切任务分支（`fix/<slug>`、`feat/<slug>` 等），推送后经 PR 落地：
  `git push -u origin <branch>` -> `gh pr create --base develop` -> CI 全绿 -> `gh pr merge <num> --rebase --delete-branch`；
  合入后删除任务分支，不同时存在多条任务分支。
- `main` 同样由 `develop` 经 PR 合入（`--base main`），发布时再从 `main` 打 `v*` tag，禁止直推。
- 不改写已提交历史（本地 rebase / amend / squash / force push 一律禁止）。

## 提交

- Conventional Commits：英文类型前缀 + 中文描述，如 `feat: 实现 slog 多目标路由核心`；正文用 `- ` 列出要点。
- 一工单一提交；提交信息承载追溯信息（工单号写在这里）。

## 编码规范

- `gofmt` 格式化；`go vet ./...` 与 `golangci-lint run ./...`（配置见 `.golangci.yml`）零告警。
- 所有导出标识符都要有中文 doc comment，并以标识符名开头（如 `// RouterHandler 实现 ...`）。
- 注释只说明做什么与必要的为什么，自含可读。**禁止**引用工单号、ADR 编号、内部规格章节号；允许引用 RFC 号等公开标准编号。
- 错误用 `fmt.Errorf("上下文: %w", err)` 包装；可判定错误返回哨兵错误（如 `os.ErrClosed`、`ErrQueueFull`）。
- 不引入 go.mod 之外的任何依赖。
- 图表一律 Mermaid；逻辑表达式用程序员符号（`&&`、`||`、`==`、`->`）。

## 测试

- 默认直接实现、用既有测试验证；仅当改动触及判定逻辑本身（路由决策、协议编码、配置转换、并发状态机）时走 TDD：先写会失败的测试，再实现。
- 测试不得依赖真实时间睡眠来"碰运气"：用轮询 + 截止时间；交付前 `go test -race ./...` 必须全绿。
- 未被测试覆盖的改动，在工单评论里说明。

## 文档

- `docs/` 只放使用文档（中文，面向使用者）；`dev-docs/` 放开发过程文档；README 保持精简并链接到 `docs/`。
- 改动公开 API 或行为时，同步更新 README 与 `docs/` 对应页面。

## Agent skills

### Issue tracker

工单与 spec 以 GitHub Issues 形式跟踪（仓库 `phgors/slogrouter`），所有操作通过 `gh` CLI 完成。详见 `dev-docs/agents/issue-tracker.md`。

### Triage labels

使用默认五个标签：`needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`、`wontfix`。详见 `dev-docs/agents/triage-labels.md`。

### Domain docs

Single-context：术语表为仓库根目录的 `CONTEXT.md`，ADR 位于 `dev-docs/adr/`。详见 `dev-docs/agents/domain.md`。
