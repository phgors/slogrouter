# Issue tracker：GitHub

本仓库的 issue 与 spec 以 GitHub Issues 形式存在。所有操作使用 `gh` CLI。

## 约定

- **创建 issue**：`gh issue create --title "..." --body "..."`。多行正文使用 heredoc。
- **读取 issue**：`gh issue view <number> --json number,title,body,labels,comments`。
- **列出 issue**：`gh issue list --state open --json number,title,body,labels,comments --jq '[.[] | {number, title, body, labels: [.labels[].name], comments: [.comments[].body]}]'`，按需加 `--label` 与 `--state` 过滤。
- **把 issue 设为父 issue 的子 issue**：`gh issue create --parent <parent> ...`，或事后 `gh issue edit <parent> --add-sub-issue <child>`（`gh` 2.94+）。旧版 `gh`：`gh api --method POST repos/<owner>/<repo>/issues/<parent>/sub_issues -F sub_issue_id=<child-db-id>`（数据库 id，见下文**阻塞**）。不支持子 issue 时，在子 issue 正文顶部写 `Part of #<parent>`。
- **阻塞**：使用 GitHub **原生 issue 依赖**，这是规范且在 UI 可见的表示。添加依赖边：`gh issue create --blocked-by <n>,<n> ...` 或 `gh issue edit <child> --add-blocked-by <blocker>`（`gh` 2.94+）。旧版 `gh`：`gh api --method POST repos/<owner>/<repo>/issues/<child>/dependencies/blocked_by -F issue_id=<blocker-db-id>`，其中 `<blocker-db-id>` 是阻塞方的数值**数据库 id**（`gh api repos/<owner>/<repo>/issues/<n> --jq .id`，**不是** `#number` 或 `node_id`）。依赖不可用时，退回到在子 issue 正文顶部写一行 `Blocked by: #<n>, #<n>`。所有阻塞方关闭后，该工单即解除阻塞。
- **统计未关闭的阻塞方**：`gh api repos/<owner>/<repo>/issues/<n> --jq .issue_dependencies_summary.blocked_by`（仅未关闭的；0 表示可开工）。`gh issue view <n> --json blockedBy` 也会列出已关闭的阻塞方，需过滤：`--jq '[.blockedBy.nodes[] | select(.state == "OPEN")] | length'`。
- **评论**：`gh issue comment <number> --body "..."`。
- **添加 / 移除标签**：`gh issue edit <number> --add-label "..."` / `--remove-label "..."`。
- **关闭**：先用 `gh issue comment <number> --body "..."` 说明原因，再 `gh issue close <number>`。对已关闭的 issue，`gh issue close --comment` 会丢弃评论但仍返回 0。

仓库由 `git remote -v` 推断；在 clone 内运行时 `gh` 会自动识别。

只向用户自己的仓库提 issue。除非用户本人拥有，绝不向 `mattpocock/skills`（本技能来源仓库）提 issue。在 fork 中 `gh` 可能默认指向上游父仓库，因此会话内首次 `gh issue create` 前用 `gh repo view --json nameWithOwner` 确认目标；若不是用户自己的仓库，先向用户确认。

## Pull request 作为 triage 入口

**PRs as a request surface: no.** _（若本仓库把外部 PR 视为功能请求，改为 `yes`；`/triage` 读取此标志。）_

设为 `yes` 时，PR 与 issue 走同一套标签与状态，使用 `gh pr` 系列等价命令：

- **读取 PR**：`gh pr view <number>`，然后 `gh pr view <number> --comments`（非 TTY 下 `--comments` 只输出评论，不含正文），`gh pr diff <number>` 查看差异。
- **列出待 triage 的外部 PR**：`gh api --paginate 'repos/{owner}/{repo}/pulls?state=open' --jq '.[] | select(.author_association | IN("OWNER","MEMBER","COLLABORATOR") | not) | {number, title, author: .user.login, author_association, labels: [.labels[].name]}'`。
- **评论 / 标签 / 关闭**：`gh pr comment`、`gh pr edit --add-label`/`--remove-label`、`gh pr close`。

GitHub 的 issue 与 PR 共用一个编号空间，单写 `#42` 可能是二者之一：先用 `gh pr view 42`，失败再用 `gh issue view 42`。

## 当技能说"publish to the issue tracker"

创建一个 GitHub issue。

## 当技能说"fetch the relevant ticket"

按上文**读取 issue**的方式读取。

## Wayfinding 操作

供 `/wayfinder` 使用。**地图（map）**是一个 issue，**子** issue 作为工单。

- **Map**：一个带 `wayfinder:map` 标签的 issue，正文包含 Notes / Decisions-so-far / Fog。`gh issue create --label wayfinder:map`。
- **子工单**：作为 GitHub 子 issue 挂到 map 下（见**把 issue 设为父 issue 的子 issue**）。不支持子 issue 时，把子工单加入 map 正文的任务列表，并在子工单正文顶部写 `Part of #<map>`。标签：`wayfinder:<type>`（`research`/`prototype`/`grilling`/`task`）。一旦认领，把工单指派给驱动它的开发者。
- **阻塞**：见**约定**中的**阻塞**。
- **Frontier 查询**：列出 map 的未关闭子工单（`gh issue list --state open`，限定于 map 的子 issue / 任务列表），剔除仍有未关闭阻塞方（见**统计未关闭的阻塞方**，或 `Blocked by` 行中的未关闭 issue）或已有 assignee 的；按 map 顺序取第一个。
- **认领**：`gh issue edit <n> --add-assignee @me`，这是会话内第一次写入。
- **解决**：`gh issue comment <n> --body "<answer>"`，然后 `gh issue close <n>`，再把上下文指针（gist + 链接）追加到 map 的 Decisions-so-far。
