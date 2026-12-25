package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (r repo) write(p, text string) {
	r.t.Helper()
	f := filepath.Join(r.dir, p)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r repo) read(p string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, p))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// tracedRepo has two independent specs; cart is linked to src/cart/ and committed.
func tracedRepo(t *testing.T) repo {
	r := newRepo(t)
	r.ok("specgate", "add", "cart", "--group", "functional", "--title", "Cart", "--body", "Holds items.", "--yes")
	r.ok("specgate", "add", "login", "--group", "functional", "--title", "Login", "--body", "Signs in.", "--yes")
	r.write("src/cart/add.ts", "add v1")
	r.write("src/cart/deep/total.ts", "total v1")
	r.write("src/login.ts", "login v1")
	r.ok("specgate", "trace", "cart", "src/cart/")
	r.reject("unchecked files: cart", "specgate", "verify")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "baseline")
	r.commit()
	return r
}

func TestPatterns(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"src/", "src/a/b.ts", true}, {"src/", "srcx/a.ts", false},
		{"src/*.ts", "src/a.ts", true}, {"src/*.ts", "src/a/b.ts", false},
		{"src/**/*.ts", "src/b.ts", true}, {"src/**/*.ts", "src/a/c/b.ts", true}, {"src/**/*.ts", "src/b.tsx", false},
		{"src/a?.ts", "src/ab.ts", true}, {"src/a?.ts", "src/a/.ts", false},
		{"a+(b).ts", "a+(b).ts", true}, {"a.ts", "axts", false},
		{"dok/é ü.md", "dok/é ü.md", true}, {"src/**", "src/line\nbreak.ts", true},
		{"specs/*.md", "specs/cart.md", true}, {"specs/*.md", "specs/CHECKS.md", false},
	} {
		if got := matches(c.pattern, c.path); got != c.want {
			t.Errorf("matches(%q, %q) = %v", c.pattern, c.path, got)
		}
	}
	for _, p := range []string{"", "/etc", "../x", "a/../../b", ":(glob)x"} {
		if _, err := cleanPattern(p); err == nil {
			t.Errorf("pattern %q should be rejected", p)
		}
	}
}

func TestCodeChangeRequiresSpecCheck(t *testing.T) {
	r := tracedRepo(t)
	r.write("src/cart/add.ts", "add v2")
	r.ok("git", "add", "-A")
	r.reject("files of cart changed: src/cart/add.ts", "git", "commit", "-m", "x")
	if o := r.ok("specgate", "pending"); strings.Contains(o, "login") {
		t.Fatalf("unrelated spec listed:\n%s", o)
	}
	r.reject("has not been modified", "specgate", "check", "cart", "--result", "updated", "--reason", "x")
	r.reject("--reason is required", "specgate", "check", "cart", "--result", "unchanged")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "refactor only")
	r.commit()
	r.reject("already checked", "specgate", "check", "cart", "--result", "unchanged", "--reason", "again")
	r.write("src/login.ts", "login v2") // not traced
	r.commit()
}

func TestSpecChangeRequiresFileCheck(t *testing.T) {
	r := tracedRepo(t)
	r.ok("specgate", "edit", "cart", "--body", "Holds at most 50 items.")
	r.ok("git", "add", "-A")
	r.reject("cart changed; check its files", "git", "commit", "-m", "x")
	r.reject("no file of cart has been modified", "specgate", "check", "cart", "--result", "updated", "--reason", "x")
	r.write("src/cart/add.ts", "add v2 limit 50")
	r.ok("specgate", "check", "cart", "--result", "updated", "--reason", "limit added")
	r.commit()
}

func TestAddedRemovedAndStrangeFiles(t *testing.T) {
	r := tracedRepo(t)
	for _, name := range []string{"src/cart/baru é.ts", "src/cart/-dash.ts", "src/cart/line\nbreak.ts", "src/cart/quote\".ts"} {
		r.write(name, "x")
		r.reject("files of cart changed", "specgate", "verify")
		r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "new file")
		r.commit()
	}
	if err := os.Remove(filepath.Join(r.dir, "src/cart/deep/total.ts")); err != nil {
		t.Fatal(err)
	}
	r.ok("git", "add", "-A")
	r.reject("src/cart/deep/total.ts", "specgate", "verify", "--staged")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "moved")
	r.commit()
}

func TestCheckThenEditIsStillCaught(t *testing.T) {
	r := tracedRepo(t)
	r.write("src/cart/add.ts", "v2")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "ok")
	r.write("src/cart/add.ts", "v3 after the check")
	r.ok("git", "add", "-A")
	r.reject("src/cart/add.ts", "git", "commit", "-m", "x")
}

func TestCoverWhyAndUntrace(t *testing.T) {
	r := tracedRepo(t)
	r.reject("file has no spec: src/login.ts", "sh", "-c", "specgate cover src/ >/dev/null && specgate verify")
	r.ok("specgate", "trace", "login", "src/login.ts")
	r.ok("specgate", "check", "login", "--result", "unchanged", "--reason", "baseline")
	r.commit()
	if o := r.ok("specgate", "why", "src/cart/deep/total.ts"); !strings.HasPrefix(o, "cart ") {
		t.Fatal(o)
	}
	r.reject("untrace them first", "specgate", "rm", "login")
	r.reject("--reason is required", "specgate", "untrace", "login", "src/login.ts")
	r.ok("specgate", "untrace", "login", "src/login.ts", "--reason", "feature dropped")
	r.reject("file has no spec: src/login.ts", "specgate", "verify")
	if !strings.Contains(r.read("specs/CHECKS.md"), "feature dropped") {
		t.Fatal("removal not logged")
	}
}

func TestArtifactDrift(t *testing.T) {
	r := tracedRepo(t)
	r.write("data.txt", "one")
	r.ok("specgate", "artifact", "copy", "--out", "out.txt", "--in", "data.txt", "--cmd", "cp data.txt out.txt")
	r.reject("artifact copy is stale", "specgate", "verify")
	r.ok("specgate", "build", "copy")
	r.commit()
	r.write("data.txt", "two")
	r.ok("git", "add", "-A")
	r.reject("artifact copy is stale", "git", "commit", "-m", "x")
	if r.read("out.txt") != "one" {
		t.Fatal("the hook must never run the artifact command")
	}
	r.ok("specgate", "build", "copy")
	r.commit()
	r.write("out.txt", "edited by hand")
	r.reject("edited outside its generator", "specgate", "verify")
	r.ok("specgate", "artifact", "copy", "--out", "out.txt", "--in", "data.txt", "--cmd", "false")
	r.reject("failed", "specgate", "build", "copy")
	r.reject("artifact copy is stale", "specgate", "verify")
}

func TestCanvasFollowsSpecs(t *testing.T) {
	r := tracedRepo(t)
	r.ok("specgate", "canvas", "docs/graph.canvas")
	r.commit()
	type node = map[string]any
	load := func() (c struct{ Nodes, Edges []node }) {
		if err := json.Unmarshal([]byte(r.read("docs/graph.canvas")), &c); err != nil {
			t.Fatal(err)
		}
		return
	}
	c := load()
	if len(c.Nodes) != 8 { // six shop specs plus cart and login
		t.Fatalf("want 8 cards, got %d", len(c.Nodes))
	}
	// Moving cards and adding a hand-made note is allowed and survives a sync.
	c.Nodes[0]["x"] = 9999
	c.Nodes = append(c.Nodes, node{"id": "note", "type": "text", "text": "mine", "x": 0, "y": -500, "width": 200, "height": 100})
	b, _ := json.Marshal(map[string]any{"nodes": c.Nodes, "edges": c.Edges, "custom": true})
	r.write("docs/graph.canvas", string(b))
	r.ok("specgate", "verify")
	// Editing spec text on the canvas is drift.
	r.write("docs/graph.canvas", strings.Replace(string(b), "Holds items.", "Holds nothing.", 1))
	r.reject("differs from the specs", "specgate", "verify")
	r.ok("specgate", "canvas", "docs/graph.canvas")
	edges := len(c.Edges)
	r.ok("specgate", "link", "cart", "login")
	c = load()
	if len(c.Nodes) != 9 || len(c.Edges) != edges+1 || c.Nodes[0]["x"] != float64(9999) || !strings.Contains(r.read("docs/graph.canvas"), `"custom": true`) {
		t.Fatalf("sync lost data: %+v", c)
	}
	r.ok("specgate", "check", "cart", "login", "--result", "unchanged", "--reason", "ok")
	r.ok("specgate", "verify")
	r.write("docs/graph.canvas", "[1,2")
	r.reject("invalid JSON", "specgate", "verify")
}

func TestCanvasCardsDoNotOverlap(t *testing.T) {
	d := emptyStore()
	for _, id := range []string{"a", "b", "c", "d"} {
		d.Specs[id] = Spec{id, "data", "T", strings.Repeat("panjang ", 200), ""}
	}
	_, next, err := d.syncCanvas(nil)
	if err != nil {
		t.Fatal(err)
	}
	d.Specs["e"] = Spec{"e", "data", "T", "x", ""}
	if _, next, err = d.syncCanvas(next); err != nil {
		t.Fatal(err)
	}
	var c struct {
		Nodes []struct{ X, Y, Width, Height float64 }
	}
	if err := json.Unmarshal(next, &c); err != nil || len(c.Nodes) != 5 {
		t.Fatal(err, len(c.Nodes))
	}
	for i, a := range c.Nodes {
		for _, b := range c.Nodes[i+1:] {
			if a.X < b.X+b.Width && b.X < a.X+a.Width && a.Y < b.Y+b.Height && b.Y < a.Y+a.Height {
				t.Fatalf("cards overlap: %+v %+v", a, b)
			}
		}
	}
}

// Each branch checks its own change; the merged combination was never checked by anyone.
func TestMergeRequiresNewFileCheck(t *testing.T) {
	r := tracedRepo(t)
	r.ok("git", "checkout", "-qb", "b")
	r.write("src/cart/add.ts", "add from b")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "b")
	r.commit()
	r.ok("git", "checkout", "-q", "main")
	r.ok("specgate", "edit", "cart", "--body", "Holds at most 9 items.")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "already so")
	r.commit()
	r.run("git", "merge", "b")
	r.reject("no merge conflict", "sh", "-c", "specgate merge && specgate merge")
	r.reject("unchecked files: cart", "specgate", "verify", "--staged")
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "checked together")
	r.commit()
	r.ok("specgate", "verify")
}

func TestOldDatabaseFormatIsKeptUntilNeeded(t *testing.T) {
	r := newRepo(t)
	r.ok("specgate", "add", "cart", "--group", "data", "--title", "Cart", "--body", "x", "--yes")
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
		t.Fatal("repos without file links must stay readable by the previous version")
	}
	r.ok("specgate", "trace", "cart", "future/")
	if ver() != 2 {
		t.Fatal("file links need format 2")
	}
	r.ok("specgate", "check", "cart", "--result", "unchanged", "--reason", "planned") // no file yet
	r.commit()
	r.write("future/a.ts", "x")
	r.reject("future/a.ts", "specgate", "verify")
}
