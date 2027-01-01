# 票 05 核实记录：Grep 正则语义漂移（ripgrep/PCRE2 vs Go RE2）

Date: 2027-01-01 · 分支 A（改描述，不引 regexp2）· 依据票 docs/spec/2027-01-01-alignment-top-gaps/05-grep-pcre2-drift.md（存主仓）

## 现状证据（本仓）

- `pkg/tool/builtin/grep.go:19-26`（改前）：描述宣称 "Search file contents using ripgrep (rg)"、"Pattern syntax: ripgrep rules apply"。
- `pkg/tool/builtin/grep.go:248`：`regexp.Compile(patternWithFlags)` —— Go `regexp`，RE2 语义（本仓 grep_search.go 逐文件读入 + regexp 匹配，非 rg 子进程）。

## 语义漂移点清单（ripgrep 默认引擎 / PCRE2 vs RE2）

| 能力 | ripgrep（Rust regex / PCRE2 -P） | Go regexp (RE2) | 示例 |
|---|---|---|---|
| 反向引用 `\1` | Rust regex 不支持；PCRE2 支持 | 不支持，编译报 invalid escape | `(a)\1` |
| 环视 lookahead `(?=...)` | PCRE2 支持（Rust regex 不支持） | 不支持，invalid or unsupported Perl syntax | `foo(?=bar)` |
| 环视 lookbehind `(?<=...)` | PCRE2 支持 | 不支持，invalid named capture | `(?<=foo)bar` |
| Unicode 属性类 `\p{...}` | 两者支持 | 支持（RE2 原生），无漂移 | `\p{Han}` |
| 字面花括号转义 | 两者均可 `interface\{\}` | 相同 | — |

结论：主要漂移为反引引用与环视；`\p{...}` 与字面转义无漂移。官方 Claude Code Grep 底层为真实 ripgrep（可含 PCRE2 能力面），ALIGNMENT_MATRIX 判 [~]。

## 改动（分支 A）

- 描述改为如实陈述 Go regexp (RE2)，明示不支持 `\1` / `(?=)` / `(?<=)` 并给出改写建议（grep.go grepToolDesc）。
- 编译失败错误信息附「RE2: backreferences (\1) and lookaround (?=)/(?<=) 不支持，改用 capture groups + 逐文件过滤」提示（grep.go Execute 编译分支）。
- 正则行为不变，零新依赖。

## 分支 B（未来可选项）

regexp2 fallback 引擎不做。若日后引入，须做依赖审计并在描述写明仍非完整 PCRE2。
