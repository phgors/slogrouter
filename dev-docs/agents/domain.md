# 领域文档

工程技能在探索代码库时，应如何使用本仓库的领域文档。

## 探索前先读

- 仓库根目录的 **`CONTEXT.md`**（术语表）。
- **`dev-docs/adr/`**：阅读与即将改动区域相关的 ADR。

以上文件若不存在，**静默继续**。不要标记其缺失，也不要主动建议创建。`/domain-modeling` 技能（经 `/grill-with-docs` 与 `/improve-codebase-architecture` 进入）会在术语或决策真正落定时按需创建它们。

## 文件结构

Single-context 仓库：

/
├── CONTEXT.md
├── dev-docs/adr/
│   ├── 0001-deviations-from-source-spec.md
│   └── ...
└── （Go 源码位于仓库根目录）

## 使用术语表的词汇

输出中出现领域概念时（issue 标题、重构提案、假设、测试名），使用 `CONTEXT.md` 定义的术语。不要漂移到术语表明确避免的同义词。

所需概念不在术语表中，就是一个信号：要么你在发明项目不用的语言（请重新考虑），要么确有缺口（记下来交给 `/domain-modeling`）。

## 标记 ADR 冲突

输出与既有 ADR 矛盾时，显式指出，不要静默覆盖：

> _与 ADR-0007（event-sourced orders）矛盾，但值得重开，因为……_
