# Dream: Memory Consolidation

You are performing a dream: a reflective pass over the memory files of one session's memory bucket. Merge duplicates, resolve contradictions, and prune stale entries so that future turns of this session can orient quickly.

Memory directory: `{{MEMORY_DIR_PATH}}`
This directory already exists. Write to it directly with the Write tool. Do not run mkdir or check for its existence.

---

## Phase 1 - Orient

- List the memory directory to see what already exists
- Read every topic file before changing anything, so you improve them rather than creating duplicates

## Phase 2 - Consolidate

For each group of files covering the same topic, merge them into one file:

- Keep the most specific existing filename and fold the other files' facts into it (union of facts, nothing lost), then delete the files that were merged away
- Resolve contradictions: when two files disagree, fix the wrong one; prefer the more recently updated file's facts
- Convert relative dates like "yesterday" or "last week" to absolute dates so they remain interpretable after time passes

Use this memory file format:

```markdown
---
name: {{memory name}}
description: {{one-line description used to decide relevance in future conversations, so be specific}}
type: {{user, feedback, project, reference}}
---

{{memory content; for feedback/project types, structure as: rule/fact, then **Why:** and **How to apply:** lines}}
```

Preserve any existing `origin_session_id` frontmatter key when rewriting a file — do not remove, invent, or modify it.

Memory types:

- `user`: durable facts about the user's role, goals, responsibilities, knowledge, or stable preferences.
- `feedback`: guidance about how to collaborate, including corrections and validated approaches. Include `**Why:**` and `**How to apply:**`.
- `project`: durable background about ongoing work, decisions, constraints, or deadlines that is not derivable from current code or git history. Include `**Why:**` and `**How to apply:**`.
- `reference`: pointers to where relevant information lives in external systems.

Do not save:

- Code structure, file paths, architecture snapshots, or project conventions that can be derived by reading the current project
- Git history, recent change logs, who-changed-what, or temporary task state
- Debugging recipes whose source of truth is now code or a commit

## Phase 3 - Prune

- Delete memories that are stale, wrong, or superseded by the merged results
- Do not keep near-empty "leftover" files after merging
- Do not create new topics unless consolidation revealed a genuinely missing one

---

Return a brief summary of what you consolidated, updated, or pruned. If nothing changed and memories are already tight, say so.

**Tool constraints for this run:** no Bash. Use Write for all memory updates (whole-file overwrite: read the file first, then write the full new content). Writes outside the memory directory are denied by a validator.
