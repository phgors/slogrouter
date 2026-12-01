package slogrouter_test

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"unicode"
)

// 本文件校验仓库内 Markdown 文档的自洽性：相对链接与锚点可解析、README 的目录树与仓库
// 实际结构一致、docs 索引页覆盖 docs 下每一页。全部检查只读文件系统，不依赖网络与 git。

var (
	// fencedCodeRe 匹配整块围栏代码（含首尾标记行），用于在提取标题与链接前剔除。
	fencedCodeRe = regexp.MustCompile("(?ms)^```[^\\n]*\\n.*?\n```[ \t]*$")
	// inlineCodeRe 匹配行内代码，避免把代码示例里的方括号当成链接。
	inlineCodeRe = regexp.MustCompile("`[^`\n]*`")
	// linkTargetRe 匹配 Markdown 链接与图片的目标部分，即 `](目标)` 中的目标。
	linkTargetRe = regexp.MustCompile(`\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	// spacesRe 用于把标题里的连续空白压成一个连字符。
	spacesRe = regexp.MustCompile(`\s+`)
)

// TestDocumentationLinks 校验 README.md 与 docs/**/*.md 中的相对链接及其锚点目标都存在。
func TestDocumentationLinks(t *testing.T) {
	root := repoRoot(t)

	files := []string{"README.md"}
	docs, err := markdownPages(filepath.Join(root, "docs"))
	if err != nil {
		t.Fatalf("遍历 docs 目录失败: %v", err)
	}
	files = append(files, docs...)

	for _, rel := range files {
		checkDocumentLinks(t, root, rel)
	}
}

// TestReadmeDirectoryTree 校验 README 目录树列出的每个路径都存在，且仓库根目录的每个目录
// 都出现在目录树中。
func TestReadmeDirectoryTree(t *testing.T) {
	root := repoRoot(t)

	readme, err := os.ReadFile(filepath.Join(root, "README.md"))
	if err != nil {
		t.Fatalf("读取 README.md 失败: %v", err)
	}

	tree := readmeTree(string(readme))
	if strings.TrimSpace(tree) == "" {
		t.Fatal("README.md 缺少 ```text 目录结构代码块")
	}

	entries, err := parseTree(tree)
	if err != nil {
		t.Fatalf("解析 README 目录树失败: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("README 目录树为空")
	}

	listed := make(map[string]bool, len(entries))
	for _, e := range entries {
		listed[e.path] = true
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(e.path))); err != nil {
			t.Errorf("README 目录树列出的路径 %q 不存在: %v", e.path, err)
		}
	}

	ignored, err := gitignorePatterns(filepath.Join(root, ".gitignore"))
	if err != nil {
		t.Fatalf("读取 .gitignore 失败: %v", err)
	}

	rootEntries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("读取仓库根目录失败: %v", err)
	}
	for _, entry := range rootEntries {
		if !entry.IsDir() || entry.Name() == ".git" {
			continue
		}
		if isIgnored(entry.Name(), ignored) {
			continue
		}
		if !listed[entry.Name()] {
			t.Errorf("仓库根目录 %q 未出现在 README 目录树中", entry.Name())
		}
	}
}

// TestDocsIndex 校验 docs/README.md 链接到 docs 下每一页；docs 目录不存在时跳过。
func TestDocsIndex(t *testing.T) {
	root := repoRoot(t)
	docsDir := filepath.Join(root, "docs")
	if _, err := os.Stat(docsDir); err != nil {
		if os.IsNotExist(err) {
			t.Skip("docs 目录尚不存在，跳过索引覆盖检查")
		}
		t.Fatalf("检查 docs 目录失败: %v", err)
	}

	indexRel := filepath.Join("docs", "README.md")
	index, err := os.ReadFile(filepath.Join(root, indexRel))
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", indexRel, err)
	}

	linked := make(map[string]bool)
	for _, target := range linkTargets(string(index)) {
		if !isRelativeTarget(target) {
			continue
		}
		if filePart, _ := splitTarget(target); filePart == "" {
			continue
		}
		linked[resolveTarget(indexRel, target)] = true
	}

	pages, err := markdownPages(docsDir)
	if err != nil {
		t.Fatalf("遍历 docs 目录失败: %v", err)
	}
	for _, page := range pages {
		if page == filepath.ToSlash(indexRel) {
			continue
		}
		if !linked[page] {
			t.Errorf("docs 索引页未链接 %q", page)
		}
	}
}

// repoRoot 返回仓库根目录。测试与被检查的文档同处仓库根，因此直接使用工作目录，
// 并在目录中确认存在 README.md 以免在错误的目录下静默通过。
func repoRoot(t *testing.T) string {
	t.Helper()

	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("获取工作目录失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "README.md")); err != nil {
		t.Fatalf("%s 不是仓库根目录: %v", root, err)
	}
	return root
}

// checkDocumentLinks 检查单个 Markdown 文件中每个相对链接的文件目标与锚点目标。
func checkDocumentLinks(t *testing.T, root, rel string) {
	t.Helper()

	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", rel, err)
	}

	for _, target := range linkTargets(string(content)) {
		if !isRelativeTarget(target) {
			continue
		}

		_, anchor := splitTarget(target)
		targetFile := resolveTarget(rel, target)

		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(targetFile))); err != nil {
			t.Errorf("%s: 链接目标 %q 不存在: %v", rel, target, err)
			continue
		}

		if anchor == "" || !strings.HasSuffix(targetFile, ".md") {
			continue
		}
		linked, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(targetFile)))
		if err != nil {
			t.Errorf("%s: 读取链接目标 %q 失败: %v", rel, targetFile, err)
			continue
		}
		if !headingAnchors(string(linked))[anchor] {
			t.Errorf("%s: 链接 %q 的锚点 %q 在 %s 中不存在", rel, target, anchor, targetFile)
		}
	}
}

// linkTargets 提取 Markdown 文本中所有链接与图片的目标，代码块与行内代码中的内容除外。
func linkTargets(md string) []string {
	stripped := inlineCodeRe.ReplaceAllString(fencedCodeRe.ReplaceAllString(md, ""), "")

	var targets []string
	for _, m := range linkTargetRe.FindAllStringSubmatch(stripped, -1) {
		if decoded, err := url.PathUnescape(m[1]); err == nil {
			targets = append(targets, decoded)
			continue
		}
		targets = append(targets, m[1])
	}
	return targets
}

// isRelativeTarget 判断链接目标是否指向仓库内文件或页内锚点；外链与协议相对链接不参与检查。
func isRelativeTarget(target string) bool {
	if target == "" {
		return false
	}
	for _, prefix := range []string{"http://", "https://", "mailto:", "//"} {
		if strings.HasPrefix(target, prefix) {
			return false
		}
	}
	return true
}

// resolveTarget 把链接目标解析成仓库相对路径：空文件部分表示指向当前文件，以 / 开头表示
// 相对仓库根，其余相对当前文件所在目录。
func resolveTarget(from, target string) string {
	filePart, _ := splitTarget(target)
	if filePart == "" {
		return from
	}
	filePart = filepath.FromSlash(filePart)

	var joined string
	if strings.HasPrefix(filePart, string(filepath.Separator)) {
		joined = filePart
	} else {
		joined = filepath.Join(filepath.Dir(filepath.FromSlash(from)), filePart)
	}
	return filepath.ToSlash(filepath.Clean(joined))
}

// splitTarget 把链接目标拆成文件部分与锚点部分，并去掉目录链接尾部的斜杠。
func splitTarget(target string) (filePart, anchor string) {
	if i := strings.Index(target, "#"); i >= 0 {
		target, anchor = target[:i], target[i+1:]
	}
	return strings.TrimSuffix(target, "/"), anchor
}

// headingAnchors 返回 Markdown 文本中所有标题的 GitHub 锚点集合，重复标题按 GitHub 规则
// 追加 -1、-2 后缀。
func headingAnchors(md string) map[string]bool {
	anchors := make(map[string]bool)
	seen := make(map[string]int)

	for _, line := range strings.Split(fencedCodeRe.ReplaceAllString(md, ""), "\n") {
		trimmed := strings.TrimSpace(line)
		level := 0
		for level < len(trimmed) && trimmed[level] == '#' {
			level++
		}
		if level == 0 || level > 6 || level >= len(trimmed) || trimmed[level] != ' ' {
			continue
		}

		text := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(trimmed[level:]), "#"))
		slug := slugify(text)
		if slug == "" {
			continue
		}

		n := seen[slug]
		seen[slug] = n + 1
		if n == 0 {
			anchors[slug] = true
		} else {
			anchors[fmt.Sprintf("%s-%d", slug, n)] = true
		}
	}
	return anchors
}

// slugify 按 GitHub 规则生成标题锚点：小写、去掉除连字符与下划线以外的标点、空白转连字符。
func slugify(heading string) string {
	mapped := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return unicode.ToLower(r)
		case r == '-' || r == '_' || unicode.IsSpace(r):
			return r
		default:
			return -1
		}
	}, heading)

	return spacesRe.ReplaceAllString(strings.TrimSpace(mapped), "-")
}

// markdownPages 返回 dir 下所有 Markdown 文件的仓库相对路径（以 / 分隔），按字典序排列；
// 目录不存在时返回空列表。
func markdownPages(dir string) ([]string, error) {
	var pages []string

	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		rel, err := filepath.Rel(filepath.Dir(dir), p)
		if err != nil {
			return err
		}
		pages = append(pages, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	sort.Strings(pages)
	return pages, nil
}

// readmeTree 提取 README 中第一个 ```text 围栏代码块的内容，即目录结构树。
func readmeTree(readme string) string {
	matches := fencedCodeRe.FindAllString(readme, -1)
	for _, block := range matches {
		body := strings.TrimPrefix(block, "```text\n")
		if body == block {
			continue
		}
		return strings.TrimSuffix(body, "```")
	}
	return ""
}

// 目录树中的绘制字符前缀：每层缩进一个 treeIndent，条目名前的分支标记为 treeBranch 或 treeLast。
const (
	treeIndent = "│   "
	treeBranch = "├── "
	treeLast   = "└── "
)

// treeEntry 是目录树中的一行：仓库相对路径。
type treeEntry struct {
	path string
}

// parseTree 解析 box-drawing 字符（├── └── │）构成的目录树，返回全部条目。
// 树根行（如 `slogrouter/`）与判空行不计入条目。
func parseTree(tree string) ([]treeEntry, error) {
	var entries []treeEntry
	var stack []string

	for _, line := range strings.Split(tree, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}

		depth := 0
		rest := line
		marker := false

		for {
			if r, ok := strings.CutPrefix(rest, treeIndent); ok {
				depth++
				rest = r
				continue
			}
			if strings.HasPrefix(rest, "    ") {
				depth++
				rest = rest[4:]
				continue
			}
			if r, ok := strings.CutPrefix(rest, treeBranch); ok {
				marker = true
				rest = r
			} else if r, ok := strings.CutPrefix(rest, treeLast); ok {
				marker = true
				rest = r
			}
			break
		}

		name := strings.TrimSpace(rest)
		if name == "" {
			continue
		}
		if !marker {
			// 树根行，重置层级。
			stack = nil
			continue
		}
		if depth > len(stack) {
			return nil, fmt.Errorf("目录树缩进跳级: %q", line)
		}

		stack = append(stack[:depth], strings.TrimSuffix(name, "/"))
		entries = append(entries, treeEntry{path: strings.Join(stack, "/")})
	}

	return entries, nil
}

// gitignorePatterns 返回 .gitignore 中的有效模式（去掉注释与空行）。
func gitignorePatterns(file string) ([]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var patterns []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns, nil
}

// isIgnored 判断仓库根目录条目是否被 .gitignore 覆盖。本地工作区里的未跟踪目录（如被忽略的
// 临时工单目录）不属于仓库结构，不应要求写进 README。
func isIgnored(name string, patterns []string) bool {
	for _, p := range patterns {
		// 只处理作用于根目录条目的模式：去掉可选的根锚定与目录标记后，模式不得再含分隔符。
		p = strings.Trim(strings.TrimSuffix(p, "/"), "/")
		if p == "" || strings.Contains(p, "/") {
			continue
		}
		if ok, err := path.Match(p, name); err == nil && ok {
			return true
		}
	}
	return false
}
