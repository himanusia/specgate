# specgate

Deterministic consistency gate for software specifications modified by LLM agents. Specs are stored in `specs/spec.db` (SQLite), rendered automatically to `specs/*.md`, and commits are blocked until every affected relation is reviewed.

## Install

```sh
npm install -g @himanusia/specgate
```

Or build locally from source:

```sh
./build.sh
npm install -g ./dist/himanusia-specgate-0.1.0.tgz
```

## Quick Start

```sh
cd your-repo
specgate init
specgate guide                  # copy rules into CLAUDE.md or AGENTS.md
specgate import specs.json      # dry run preview
specgate import specs.json --yes
```

See `examples/shop.json` for the input format. Free-form text, SRS documents, user stories, or OpenAPI files are structured by the agent into this JSON format and approved by a human before saving.

## Daily Workflow

```sh
specgate get cart-page
specgate edit cart-page --body "Displays cart items from [[cart-endpoint]]. Supports promo codes."
specgate pending
specgate check cart-page checkout-page --result unchanged --reason "No checkout change needed"
specgate graph                  # print Mermaid graph
git add specs && git commit
```

A relation `A -> B` means `B` must be reviewed whenever `A` changes. Run `specgate help` for all commands.

## Files, Generated Artifacts, and Canvas

```sh
specgate trace cart-page "src/cart/"         # link a spec to its implementation
specgate why src/cart/add.ts                 # which specs does this file implement?
specgate check cart-page --result unchanged --reason "Refactor only"
specgate cover "src/"                        # reject new files that belong to no spec
specgate artifact board --in "src/story/,specs/*.md" --out "docs/board.canvas" --cmd "npm run board"
specgate build board                         # regenerate and record inputs and outputs
specgate canvas docs/spec-graph.canvas       # Obsidian canvas kept equal to the spec graph
```

A traced spec must be checked again whenever its text or any of its files change. Specgate compares Git blob hashes, so the result is deterministic. Hooks never run an artifact command; they only report that it is stale. On a canvas, specgate owns the cards and arrows whose id starts with `sg-`; positions and hand-made notes are preserved. The database moves to format 2 the first time any of these features is used, and older versions then refuse to open it.

## Facts

When a number or name is repeated across code, docs, and tests, a spec can own it as a fact with one source:

```sh
specgate fact limits max-mb --source limits.ts --match 'MAX_MB = (\d+)' --says '{} MB per release' --except docs/old-changelog.md
specgate facts [--json]                       # list values and every matching copy
specgate fact max-mb --fix                    # rewrite stale copies outside the source and --except
specgate fact max-mb --remove --reason "..."  # remove a fact and log the reason
```

Use `--scale N` to multiply numeric values from the source, repeat `--says` for alternate phrasings, and limit the search with `--in <pattern>` or exclude paths with `--except <pattern>`. `specgate verify` checks every Git-tracked text file and fails on stale copies (`file:line: says X, source says Y`), a missing source, no match, or more than one match. `specgate verify --staged` checks the staged index. Using facts moves `specs/spec.db` to format 3; existing databases without facts stay unchanged.

## Limitations

- Specgate detects that a linked file changed, not whether the change is correct; the reason in `specs/CHECKS.md` needs human review.

- Unrecorded relations cannot be detected automatically.
- Semantically wrong reasons are still accepted by the gate, so review `specs/CHECKS.md` in pull requests.
- Local hooks can be skipped with `git commit --no-verify`; run `specgate verify` in CI.
- Each spec can only be edited once per commit to prevent agent loops; further edits require `--human` in an interactive terminal.
- Resolve cross-branch conflicts on `specs/spec.db` using `specgate merge`.
