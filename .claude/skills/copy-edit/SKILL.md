---
name: copy-edit
description: How to write and edit clear docs and specs. Use when writing or editing READMEs, specs, design notes or any documentation in this repository.
---

# Documentation

Docs are the primary way we understand the software stored in this repository.

## Sentences

- Aim for under 18 words per sentence. Split anything longer.
- One idea per sentence.
- Use active voice and present tense.
- No introductory fluff, hedging, or restating the obvious.

## Structure

- Use short bullets and tables instead of narrative paragraphs.
- Lead with purpose and scope. State what is out of scope.
- Give concrete values: limits, defaults, units. Avoid "fast", "large", "soon".
- Define each term once and use it consistently.
- Put identifiers, flags, paths and commands in code formatting.
- List open questions explicitly instead of hedging in prose.

## Editing rules

- Keep every technical fact, number and constraint. Tightening must not drop information.
- Do not duplicate what the code already says. Link to it.
- Prefer a table when items share the same attributes.
- Always use mermaid graphs for diagrams

## Examples

### Good

Input: a dense paragraph about PutMetricData (see Bad below).

Introduce every table with a sentence that says what it contains. Do not leave a table unexplained.

`PutMetricData` limits and options:

| Item | Detail |
|---|---|
| `Values`, `Counts` | Up to 150 values per metric per call. |
| Percentile statistics | Supported on `Values`. |
| `StorageResolution = 1` | Creates a high-resolution metric. |
| Read period (high resolution) | 1, 5, 10, 30 or a multiple of 60 s. |
| Retention (sub-minute periods) | 3 hours. |

### Bad

> PutMetricData takes Values and Counts (up to 150 values per metric per call) and supports percentile statistics on them; StorageResolution = 1 makes a high-resolution metric, readable with a period of 1, 5, 10, 30 or a multiple of 60 s, retained at sub-minute periods for 3 hours.

Why it is bad: one sentence carries five facts, so a reader cannot scan or look up a single limit.

### Weak rewrite

Splitting the sentence into shorter ones is better, but it is still narrative prose.

> PutMetricData takes `Values` and `Counts`. It accepts up to 150 values per metric per call. It supports percentile statistics on them. Set `StorageResolution = 1` to make a high-resolution metric. High-resolution metrics are readable with a period of 1, 5, 10, 30 or a multiple of 60 s. Metrics with sub-minute periods are retained for 3 hours.

Use the table in Good instead.
