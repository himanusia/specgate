package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func factRepo(t *testing.T) repo {
	r := newRepo(t)
	r.ok("specgate", "add", "limits", "--group", "constraint", "--title", "Release limits", "--body", "Limits release size.", "--yes")
	r.write("limits.ts", "export const MAX_MB = 40;\n")
	r.write("docs/guide.md", "Each upload allows 40 MB per release.\n")
	r.write("docs/old-changelog.md", "v1 allowed 25 MB per release.\n")
	r.write("README.md", "Limit is 40 MB per release.\n")
	r.commit()
	return r
}

func TestFactStaleCopyAndChangedSource(t *testing.T) {
	r := factRepo(t)
	r.ok("specgate", "fact", "limits", "max-mb",
		"--source", "limits.ts",
		"--match", `MAX_MB = (\d+)`,
		"--says", "{} MB per release",
		"--except", "docs/old-changelog.md")
	r.ok("specgate", "verify")

	// Stale copy in unlinked doc is caught with file:line: says X, source says Y.
	r.write("docs/guide.md", "Intro line\n\nEach upload allows 25 MB per release.\n")
	r.reject("docs/guide.md:3: says 25, source says 40", "specgate", "verify")

	// Fix docs/guide.md, then change the source constant.
	r.write("docs/guide.md", "Intro line\n\nEach upload allows 40 MB per release.\n")
	r.ok("specgate", "verify")
	r.write("limits.ts", "export const MAX_MB = 50;\n")
	r.reject("says 40, source says 50", "specgate", "verify")
}

func TestFactExcludedFileAndFix(t *testing.T) {
	r := factRepo(t)
	r.ok("specgate", "fact", "limits", "max-mb",
		"--source", "limits.ts",
		"--match", `MAX_MB = (\d+)`,
		"--says", "{} MB per release",
		"--except", "docs/old-changelog.md")
	r.write("docs/guide.md", "Allows 25 MB per release.\n")
	r.write("README.md", "Limit is 30 MB per release.\n")

	out := r.ok("specgate", "fact", "max-mb", "--fix")
	if !strings.Contains(out, "docs/guide.md:1") || !strings.Contains(out, "README.md:1") {
		t.Fatalf("expected --fix to print changed lines, got:\n%s", out)
	}
	if strings.Contains(out, "old-changelog.md") || strings.Contains(out, "limits.ts") {
		t.Fatalf("--fix must not touch source or excluded file, got:\n%s", out)
	}
	if got := r.read("docs/guide.md"); got != "Allows 40 MB per release.\n" {
		t.Fatalf("unexpected guide.md content: %q", got)
	}
	if got := r.read("README.md"); got != "Limit is 40 MB per release.\n" {
		t.Fatalf("unexpected README.md content: %q", got)
	}
	if got := r.read("docs/old-changelog.md"); got != "v1 allowed 25 MB per release.\n" {
		t.Fatalf("excluded file was modified: %q", got)
	}
	if got := r.read("limits.ts"); got != "export const MAX_MB = 40;\n" {
		t.Fatalf("source file was modified: %q", got)
	}
	r.ok("specgate", "verify")
}

func TestFactStagedVsWorkingTree(t *testing.T) {
	r := factRepo(t)
	r.ok("specgate", "fact", "limits", "max-mb",
		"--source", "limits.ts",
		"--match", `MAX_MB = (\d+)`,
		"--says", "{} MB per release",
		"--except", "docs/old-changelog.md")
	r.commit()

	// Change working tree only: verify fails, verify --staged passes.
	r.write("docs/guide.md", "Each upload allows 25 MB per release.\n")
	r.reject("docs/guide.md:1: says 25, source says 40", "specgate", "verify")
	r.ok("specgate", "verify", "--staged")

	// Stage stale copy: verify --staged fails.
	r.ok("git", "add", "docs/guide.md")
	r.reject("docs/guide.md:1: says 25, source says 40", "specgate", "verify", "--staged")

	// Fix working tree only: verify passes, verify --staged still fails until staged.
	r.write("docs/guide.md", "Each upload allows 40 MB per release.\n")
	r.ok("specgate", "verify")
	r.reject("docs/guide.md:1: says 25, source says 40", "specgate", "verify", "--staged")
	r.ok("git", "add", "docs/guide.md")
	r.ok("specgate", "verify", "--staged")
}

func TestFactSourceErrors(t *testing.T) {
	r := factRepo(t)
	r.ok("specgate", "fact", "limits", "max-mb",
		"--source", "limits.ts",
		"--match", `MAX_MB = (\d+)`,
		"--says", "{} MB per release",
		"--except", "docs/old-changelog.md")

	// No match in source.
	r.write("limits.ts", "export const OTHER = 40;\n")
	r.reject("no match", "specgate", "verify")

	// Two matches in source.
	r.write("limits.ts", "export const MAX_MB = 40;\nexport const MAX_MB = 50;\n")
	r.reject("more than one match", "specgate", "verify")

	// Missing source file.
	if err := os.Remove(filepath.Join(r.dir, "limits.ts")); err != nil {
		t.Fatal(err)
	}
	r.reject("missing source", "specgate", "verify")
}

func TestFactScaleMultipleSaysAndList(t *testing.T) {
	r := factRepo(t)
	r.write("timeout.ts", "export const TIMEOUT_MS = 5000;\n")
	r.write("docs/timeout.md", "Times out after 5 seconds.\nDefault timeout: 5s.\n")
	r.commit()

	r.ok("specgate", "fact", "limits", "timeout-s",
		"--source", "timeout.ts",
		"--match", `TIMEOUT_MS = (\d+)`,
		"--scale", "0.001",
		"--says", "{} seconds",
		"--says", "timeout: {}s",
		"--in", "docs/")
	r.ok("specgate", "verify")

	out := r.ok("specgate", "facts")
	if !strings.Contains(out, "timeout-s") || !strings.Contains(out, "5") || !strings.Contains(out, "docs/timeout.md:1") || !strings.Contains(out, "docs/timeout.md:2") {
		t.Fatalf("unexpected facts output:\n%s", out)
	}

	raw := r.ok("specgate", "facts", "--json")
	var items []map[string]any
	if err := json.Unmarshal([]byte(raw), &items); err != nil || len(items) != 1 {
		t.Fatalf("unexpected facts --json: %v\n%s", err, raw)
	}
	if items[0]["value"] != "5" {
		t.Fatalf("expected scaled value \"5\", got %v", items[0]["value"])
	}

	// Remove requires --reason and logs to CHECKS.md.
	r.reject("--reason is required", "specgate", "fact", "timeout-s", "--remove")
	r.ok("specgate", "fact", "timeout-s", "--remove", "--reason", "timeout moved to env")
	if !strings.Contains(r.read("specs/CHECKS.md"), "timeout moved to env") {
		t.Fatal("removed fact reason not logged in CHECKS.md")
	}
	r.ok("specgate", "verify")
}

func TestCoverageWarnsWithoutCoverPattern(t *testing.T) {
	r := newRepo(t)
	out := r.ok("specgate", "coverage")
	if !strings.Contains(out, "Warning:") || !strings.Contains(out, "cover") {
		t.Fatalf("expected coverage warning when no cover pattern is set, got:\n%s", out)
	}
	// Once a cover pattern is set, the warning disappears.
	r.ok("specgate", "cover", "src/")
	out = r.ok("specgate", "coverage")
	if strings.Contains(out, "Warning:") {
		t.Fatalf("unexpected warning after cover pattern is set:\n%s", out)
	}
}

func TestFactDatabaseVersionCompatibility(t *testing.T) {
	r := newRepo(t)
	ver := func() (v int) {
		db, err := openDB(filepath.Join(r.dir, dbFile), "ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return
	}
	if ver() != 1 {
		t.Fatalf("expected user_version 1 without traces/facts, got %d", ver())
	}
	r.ok("specgate", "add", "limits", "--group", "constraint", "--title", "Limits", "--body", "Limits.", "--yes")
	r.write("limits.ts", "export const MAX_MB = 40;\n")
	r.commit()
	r.ok("specgate", "fact", "limits", "max-mb", "--source", "limits.ts", "--match", `MAX_MB = (\d+)`, "--says", "{} MB")
	if ver() != 3 {
		t.Fatalf("expected user_version 3 with facts, got %d", ver())
	}
}

func TestGuideMentionsFacts(t *testing.T) {
	r := newRepo(t)
	if out := r.ok("specgate", "guide"); !strings.Contains(out, "specgate fact") {
		t.Fatalf("guide should mention facts:\n%s", out)
	}
}

func TestFactFixOverlappingSays(t *testing.T) {
	r := factRepo(t)
	r.write("limits.ts", "export const MAX_MB = 100;\n")
	r.write("docs/guide.md", "Allows 40 MB per release, then stops.\n")
	r.ok("specgate", "fact", "limits", "max-mb",
		"--source", "limits.ts",
		"--match", `MAX_MB = (\d+)`,
		"--says", "{} MB per release",
		"--says", "Allows {} MB",
		"--except", "docs/old-changelog.md")
	r.ok("specgate", "fact", "max-mb", "--fix")
	if got := r.read("docs/guide.md"); got != "Allows 100 MB per release, then stops.\n" {
		t.Fatalf("overlapping forms corrupted the file: %q", got)
	}
}
