package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var binary string

func TestMain(m *testing.M) {
	d, err := os.MkdirTemp("", "specgate-test")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(d, "specgate")
	if o, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		panic(string(o))
	}
	os.Setenv("PATH", d+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

type repo struct {
	t   *testing.T
	dir string
}

func (r repo) run(name string, a ...string) (string, bool) {
	c := exec.Command(name, a...)
	c.Dir = r.dir
	o, err := c.CombinedOutput()
	return string(o), err == nil
}
func (r repo) ok(a ...string) string {
	r.t.Helper()
	o, ok := r.run(a[0], a[1:]...)
	if !ok {
		r.t.Fatalf("%v should succeed:\n%s", a, o)
	}
	return o
}
func (r repo) reject(contains string, a ...string) {
	r.t.Helper()
	o, ok := r.run(a[0], a[1:]...)
	if ok || !strings.Contains(o, contains) {
		r.t.Fatalf("%v should fail containing %q:\n%s", a, contains, o)
	}
}
func (r repo) commit() { r.t.Helper(); r.ok("git", "add", "-A"); r.ok("git", "commit", "-qm", "x") }

const shopJSON = `{"specs":[
{"id":"product-page","group":"interface","title":"Product page","body":"Shows products.","relations":["cart-page"]},
{"id":"cart-page","group":"interface","title":"Cart page","body":"Loads from [[cart-endpoint]].","relations":["checkout-page","cart-endpoint"]},
{"id":"checkout-page","group":"interface","title":"Checkout page","body":"Shows total.","relations":["checkout-endpoint"]},
{"id":"cart-data","group":"data","title":"Cart data","body":"Stores cart items.","relations":["cart-endpoint"]},
{"id":"cart-endpoint","group":"interface","title":"Cart endpoint","body":"Reads [[cart-data]].","relations":["cart-page","cart-data","checkout-endpoint"]},
{"id":"checkout-endpoint","group":"interface","title":"Checkout endpoint","body":"Processes payment.","relations":["checkout-page"]}]}`

func newRepo(t *testing.T) repo {
	r := repo{t, t.TempDir()}
	r.ok("git", "init", "-qb", "main")
	for _, k := range [][2]string{{"user.name", "Tester"}, {"user.email", "test@example.com"}, {"commit.gpgsign", "false"}, {"core.hooksPath", ".git/hooks"}} {
		r.ok("git", "config", k[0], k[1])
	}
	r.ok("specgate", "init")
	p := filepath.Join(t.TempDir(), "shop.json")
	os.WriteFile(p, []byte(shopJSON), 0o644)
	if o := r.ok("specgate", "import", p); !strings.Contains(o, "Not saved") {
		t.Fatal("import without --yes must not save")
	}
	r.ok("specgate", "import", p, "--yes")
	r.commit()
	return r
}

func TestPromoCodeFlow(t *testing.T) {
	r := newRepo(t)
	o := r.ok("specgate", "edit", "cart-page", "--body", "Loads from [[cart-endpoint]]. Supports promo codes.")
	if !strings.Contains(o, "2 pending relation(s)") || strings.Contains(o, "product-page") {
		t.Fatal(o)
	}
	r.ok("git", "add", "-A")
	r.reject("unchecked relation", "git", "commit", "-m", "x")
	r.reject("has not been modified", "specgate", "check", "cart-page", "checkout-page", "--result", "updated", "--reason", "a")
	r.reject("--reason is required", "specgate", "check", "cart-page", "checkout-page", "--result", "unchanged")
	r.ok("specgate", "edit", "checkout-page", "--body", "Shows total and discount.")
	r.ok("specgate", "edit", "cart-endpoint", "--body", "Reads [[cart-data]] and accepts promo codes.")
	r.ok("specgate", "check", "cart-page", "checkout-page", "--result", "updated", "--reason", "added discount")
	o = r.ok("specgate", "check", "cart-page", "cart-endpoint", "--result", "updated", "--reason", "added promo code")
	if !strings.Contains(o, "3 pending relation(s)") {
		t.Fatal(o)
	}
	r.reject("ask a human", "specgate", "edit", "cart-page", "--body", "Again.")
	r.reject("interactively by a human", "specgate", "edit", "cart-page", "--body", "Again.", "--human")
	for _, x := range [][2]string{{"checkout-page", "checkout-endpoint"}, {"cart-endpoint", "checkout-endpoint"}, {"cart-endpoint", "cart-data"}} {
		o = r.ok("specgate", "check", x[0], x[1], "--result", "unchanged", "--reason", "not affected")
	}
	if !strings.Contains(o, "All relations reviewed") {
		t.Fatal(o)
	}
	r.reject("unchecked relation", "git", "commit", "-m", "staged index is stale") // hook checks staged index
	r.commit()
	if o := r.ok("specgate", "get", "cart-page", "--json"); strings.Count(o, "Tester: x") != 2 {
		t.Fatal(o)
	}
	r.ok("specgate", "edit", "cart-page", "--title", "Shopping Cart") // edit limit resets after commit
}

func TestCheckRejectsWrongDirection(t *testing.T) {
	r := newRepo(t)
	r.ok("specgate", "edit", "cart-page", "--body", "Loads from [[cart-endpoint]]. Supports promo codes.")
	// One-way relation cart-page -> checkout-page cannot be reversed.
	r.reject("relation not found", "specgate", "check", "checkout-page", "cart-page", "--result", "updated", "--reason", "bypass")
	r.reject("relation not found", "specgate", "check", "checkout-page", "cart-page", "--result", "unchanged", "--reason", "bypass")
	// Bidirectional cart-page <-> cart-endpoint: cart-endpoint did not change, so reversing must fail.
	r.reject("has not changed since the last review", "specgate", "check", "cart-endpoint", "cart-page", "--result", "updated", "--reason", "bypass")
	r.reject("has not changed since the last review", "specgate", "check", "cart-endpoint", "cart-page", "--result", "unchanged", "--reason", "bypass")
	// Correct direction with unchanged succeeds.
	r.ok("specgate", "check", "cart-page", "checkout-page", "--result", "unchanged", "--reason", "no impact")
	r.ok("specgate", "check", "cart-page", "cart-endpoint", "--result", "unchanged", "--reason", "no impact")
	r.commit()
}

func TestManualEditRejected(t *testing.T) {
	r := newRepo(t)
	p := filepath.Join(r.dir, "specs", "checkout-page.md")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, append(b, "manual edit\n"...), 0o644)
	r.ok("git", "add", "-A")
	r.reject("edited manually", "git", "commit", "-m", "x")
	r.reject("differs from spec.db", "specgate", "edit", "cart-data", "--body", "New.")
	r.ok("git", "restore", "--staged", "--worktree", "specs")
	os.WriteFile(filepath.Join(r.dir, "specs", "stray.md"), []byte("x"), 0o644)
	r.reject("unknown file", "specgate", "verify")
	os.Remove(filepath.Join(r.dir, "specs", "stray.md"))
	// Stray .md files inside subdirectories must also be rejected locally and when staged.
	sub := filepath.Join(r.dir, "specs", "sub")
	os.MkdirAll(sub, 0o755)
	os.WriteFile(filepath.Join(sub, "stray.md"), []byte("x"), 0o644)
	r.reject("unknown file: specs/sub/stray.md", "specgate", "verify")
	r.ok("git", "add", "-A")
	r.reject("unknown file: specs/sub/stray.md", "git", "commit", "-m", "x")
	r.ok("git", "rm", "-qf", "specs/sub/stray.md")
	os.Remove(sub)
	r.ok("git", "rm", "-q", "--cached", "specs/spec.db")
	r.reject("spec.db is missing", "git", "commit", "-m", "x")
}

func TestReferencesAndRelations(t *testing.T) {
	r := newRepo(t)
	r.ok("specgate", "edit", "cart-data", "--body", "See [[product-page]] and [[ghost]].")
	r.reject("relation product-page -> cart-data is missing", "specgate", "verify")
	r.reject("missing spec: ghost", "specgate", "verify")
	// Linking only the reverse direction (cart-data -> product-page) does not satisfy incoming ref rule.
	r.ok("specgate", "link", "cart-data", "product-page")
	r.reject("relation product-page -> cart-data is missing", "specgate", "verify")
	// Linking product-page -> cart-data satisfies the reference rule.
	r.ok("specgate", "link", "product-page", "cart-data")
	r.reject("missing spec: ghost", "specgate", "verify")
	if o, _ := r.run("specgate", "verify"); strings.Contains(o, "is missing") {
		t.Fatalf("reference relation should now be satisfied:\n%s", o)
	}
	r.reject("spec not found", "specgate", "link", "cart-data", "ghost")
	r.reject("--reason is required", "specgate", "unlink", "product-page", "cart-page")
	r.reject("still has relation", "specgate", "rm", "product-page")
	r.reject("invalid group", "specgate", "add", "x", "--group", "other", "--title", "X", "--body", "x", "--yes")
}

func TestDeterministicFiles(t *testing.T) {
	r := newRepo(t)
	r.ok("specgate", "edit", "product-page", "--owner", "Alice")
	r.ok("specgate", "edit", "product-page", "--owner", "")
	if o := r.ok("git", "status", "--porcelain"); o != "" {
		t.Fatalf("identical content should produce identical files:\n%s", o)
	}
}

func TestFullCommandsAndGraph(t *testing.T) {
	r := newRepo(t)
	if o := r.ok("specgate", "guide"); !strings.Contains(o, "specgate pending") {
		t.Fatal(o)
	}
	if o := r.ok("specgate", "list"); !strings.Contains(o, "cart-page") || !strings.Contains(o, "cart-data") {
		t.Fatal(o)
	}
	if o := r.ok("specgate", "list", "--json"); !strings.Contains(o, `"id": "checkout-page"`) {
		t.Fatal(o)
	}
	// Dry-run add without --yes does not save; with --yes and --both it saves.
	if o := r.ok("specgate", "add", "promo-rule", "--group", "constraint", "--title", "Promo rule", "--body", "Max discount is 50%.", "--both", "cart-page"); !strings.Contains(o, "Not saved") {
		t.Fatal(o)
	}
	r.ok("specgate", "add", "promo-rule", "--group", "constraint", "--title", "Promo rule", "--body", "Max discount is 50%.", "--both", "cart-page", "--yes")
	// Mermaid graph shows the new unchecked relation.
	g := r.ok("specgate", "graph")
	if !strings.Contains(g, "flowchart LR") || !strings.Contains(g, "Promo rule") || !strings.Contains(g, "<-->|unchecked|") {
		t.Fatalf("unexpected graph output:\n%s", g)
	}
	// Unlink both directions, delete the spec, and check CHECKS.md records the removal.
	r.ok("specgate", "unlink", "promo-rule", "cart-page", "--reason", "no longer needed")
	r.ok("specgate", "unlink", "cart-page", "promo-rule", "--reason", "no longer needed")
	r.ok("specgate", "rm", "promo-rule")
	checksMD, err := os.ReadFile(filepath.Join(r.dir, "specs", "CHECKS.md"))
	if err != nil || !strings.Contains(string(checksMD), "promo-rule -> cart-page") {
		t.Fatalf("removed relation missing from CHECKS.md: %v\n%s", err, string(checksMD))
	}
	r.commit()
}

func TestBranchMerge(t *testing.T) {
	r := newRepo(t)
	r.ok("git", "checkout", "-qb", "feature")
	r.ok("specgate", "edit", "product-page", "--body", "Shows products and stock.")
	r.ok("specgate", "check", "product-page", "cart-page", "--result", "unchanged", "--reason", "stock not shown in cart")
	r.commit()
	r.ok("git", "checkout", "-q", "main")
	editCart := func(body string) {
		r.ok("specgate", "edit", "cart-page", "--body", body)
		for _, k := range []string{"checkout-page", "cart-endpoint"} {
			r.ok("specgate", "check", "cart-page", k, "--result", "unchanged", "--reason", "copy only")
		}
		r.commit()
	}
	editCart("Loads from [[cart-endpoint]]. Updated cart.")
	if _, ok := r.run("git", "merge", "feature"); ok {
		t.Fatal("expected merge conflict")
	}
	o := r.ok("specgate", "merge")
	if !strings.Contains(o, "product-page -> cart-page") {
		t.Fatalf("pair changed across branches must be re-checked:\n%s", o)
	}
	r.reject("unchecked relation", "git", "commit", "-m", "merge")
	r.ok("specgate", "check", "product-page", "cart-page", "--result", "unchanged", "--reason", "compatible")
	r.commit()

	r.ok("git", "checkout", "-qb", "conflict")
	editCart("Loads from [[cart-endpoint]]. Version A.")
	r.ok("git", "checkout", "-q", "main")
	editCart("Loads from [[cart-endpoint]]. Version B.")
	r.run("git", "merge", "conflict")
	r.reject("modified on both branches", "specgate", "merge")
	r.ok("specgate", "merge", "--pick", "cart-page=theirs")
	if o := r.ok("specgate", "get", "cart-page"); !strings.Contains(o, "Version A.") {
		t.Fatal(o)
	}
}

func TestExistingHookPreserved(t *testing.T) {
	r := repo{t, t.TempDir()}
	r.ok("git", "init", "-q")
	r.ok("git", "config", "core.hooksPath", ".git/hooks")
	p := filepath.Join(r.dir, ".git", "hooks", "pre-commit")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, []byte("#!/bin/sh\necho old-hook\nexit 0\n"), 0o755)
	r.ok("specgate", "init")
	r.ok("specgate", "init")
	b, _ := os.ReadFile(p)
	if strings.Count(string(b), hookMarker) != 1 || !strings.Contains(string(b), "old-hook") {
		t.Fatal(string(b))
	}
}

func TestRobustnessAndBoundary(t *testing.T) {
	r := newRepo(t)

	// Boundary & invalid inputs: reserved ID, invalid ID format, empty/whitespace body, multiline title, self-link.
	r.reject("reserved", "specgate", "add", "checks", "--group", "functional", "--title", "X", "--body", "x", "--yes")
	r.reject("invalid id", "specgate", "add", "Cart_Page!", "--group", "functional", "--title", "X", "--body", "x", "--yes")
	r.reject("cannot be empty", "specgate", "add", "empty-body", "--group", "functional", "--title", "Empty", "--body", "   ", "--yes")
	r.reject("single non-empty line", "specgate", "add", "multi-title", "--group", "functional", "--title", "Line1\nLine2", "--body", "ok", "--yes")
	r.reject("cannot relate to itself", "specgate", "link", "cart-page", "cart-page")

	// Special / unusual characters in title, owner, body, and check reason (quotes, pipes, Unicode, malformed brackets).
	r.ok("specgate", "add", "edge-spec",
		"--group", "quality",
		"--title", `Spec "Khusus" | Batas <= 2s (α/β)`,
		"--owner", "Tim | QA & Dev",
		"--body", "Mendukung Rp10.000, karakter [tunggal], [[cart-page]], dan simbol | \" ' \\.",
		"--to", "cart-page",
		"--yes")
	r.ok("specgate", "link", "cart-page", "edge-spec")
	r.ok("specgate", "check", "edge-spec", "cart-page", "--result", "unchanged", "--reason", "Ada | pipa\ndan baris baru \"aman\"")
	r.ok("specgate", "verify")
	r.commit()

	// Verify Markdown table escaping in CHECKS.md and Mermaid quote escaping in graph output.
	checksMD, err := os.ReadFile(filepath.Join(r.dir, "specs", "CHECKS.md"))
	if err != nil || !strings.Contains(string(checksMD), `Ada \| pipa dan baris baru "aman"`) {
		t.Fatalf("CHECKS.md failed to escape special characters:\n%s", string(checksMD))
	}
	if g := r.ok("specgate", "graph"); !strings.Contains(g, `#quot;Khusus#quot;`) {
		t.Fatalf("graph output failed to escape quotes:\n%s", g)
	}

	// Cycle termination boundary: A -> B -> C -> A must still stop when agent tries to edit a node twice before commit.
	r.ok("specgate", "add", "cyc-a", "--group", "functional", "--title", "Cycle A", "--body", "A", "--yes")
	r.ok("specgate", "add", "cyc-b", "--group", "functional", "--title", "Cycle B", "--body", "B", "--yes")
	r.ok("specgate", "add", "cyc-c", "--group", "functional", "--title", "Cycle C", "--body", "C", "--yes")
	r.ok("specgate", "link", "cyc-a", "cyc-b")
	r.ok("specgate", "link", "cyc-b", "cyc-c")
	r.ok("specgate", "link", "cyc-c", "cyc-a")
	for _, p := range [][2]string{{"cyc-a", "cyc-b"}, {"cyc-b", "cyc-c"}, {"cyc-c", "cyc-a"}} {
		r.ok("specgate", "check", p[0], p[1], "--result", "unchanged", "--reason", "init cycle")
	}
	r.commit()

	r.ok("specgate", "edit", "cyc-a", "--body", "A v2")
	r.ok("specgate", "edit", "cyc-b", "--body", "B v2")
	r.ok("specgate", "edit", "cyc-c", "--body", "C v2")
	r.reject("already edited once", "specgate", "edit", "cyc-a", "--body", "A v3")
}

func TestImportValidatesReferences(t *testing.T) {
	r := repo{t, t.TempDir()}
	r.ok("git", "init", "-qb", "main")
	for _, k := range [][2]string{{"user.name", "Tester"}, {"user.email", "test@example.com"}, {"commit.gpgsign", "false"}, {"core.hooksPath", ".git/hooks"}} {
		r.ok("git", "config", k[0], k[1])
	}
	r.ok("specgate", "init")

	// Missing incoming relation (a references [[b]], but b does not have relation b -> a).
	badRel := `{"specs":[
		{"id":"a","group":"functional","title":"Spec A","body":"Uses [[b]].","owner":"","relations":["b"]},
		{"id":"b","group":"data","title":"Spec B","body":"Data B.","owner":"","relations":[]}
	]}`
	pBadRel := filepath.Join(t.TempDir(), "bad-rel.json")
	os.WriteFile(pBadRel, []byte(badRel), 0o644)
	r.reject("relation b -> a is missing", "specgate", "import", pBadRel)
	r.reject("relation b -> a is missing", "specgate", "import", pBadRel, "--yes")

	// Missing target spec in [[ghost]].
	badRef := `{"specs":[
		{"id":"a","group":"functional","title":"Spec A","body":"Uses [[ghost]].","owner":"","relations":[]}
	]}`
	pBadRef := filepath.Join(t.TempDir(), "bad-ref.json")
	os.WriteFile(pBadRef, []byte(badRef), 0o644)
	r.reject("references missing spec: ghost", "specgate", "import", pBadRef)
}

func TestAddFromAndWarnings(t *testing.T) {
	r := newRepo(t)
	// --from declares incoming dependency in one shot so [[cart-page]] passes verify immediately.
	r.ok("specgate", "add", "promo-banner",
		"--group", "interface",
		"--title", "Promo banner",
		"--body", "Reads [[cart-page]].",
		"--from", "cart-page",
		"--yes")
	r.ok("specgate", "check", "cart-page", "promo-banner", "--result", "unchanged", "--reason", "banner added")
	r.ok("specgate", "verify")
	r.commit()

	// Unlinked reference on edit prints actionable warning.
	o := r.ok("specgate", "edit", "promo-banner", "--body", "Reads [[cart-page]] and [[checkout-page]].")
	if !strings.Contains(o, "Warning:") || !strings.Contains(o, "specgate link checkout-page promo-banner") {
		t.Fatalf("expected actionable warning on edit, got:\n%s", o)
	}
}

func TestListAndGraphFilters(t *testing.T) {
	r := newRepo(t)

	// list --group and --prefix
	o := r.ok("specgate", "list", "--group", "data")
	if !strings.Contains(o, "cart-data") || strings.Contains(o, "cart-page") {
		t.Fatalf("unexpected list --group output:\n%s", o)
	}
	o = r.ok("specgate", "list", "--prefix", "checkout-")
	if !strings.Contains(o, "checkout-page") || !strings.Contains(o, "checkout-endpoint") || strings.Contains(o, "cart-page") {
		t.Fatalf("unexpected list --prefix output:\n%s", o)
	}
	r.reject("invalid group", "specgate", "list", "--group", "unknown")

	// graph --prefix and --focus (1-hop neighborhood)
	g := r.ok("specgate", "graph", "--prefix", "checkout-")
	if !strings.Contains(g, "Checkout page") || !strings.Contains(g, "Checkout endpoint") || strings.Contains(g, "Product page") {
		t.Fatalf("unexpected graph --prefix output:\n%s", g)
	}
	gf := r.ok("specgate", "graph", "--focus", "product-page")
	if !strings.Contains(gf, "Product page") || !strings.Contains(gf, "Cart page") || strings.Contains(gf, "Cart data") {
		t.Fatalf("unexpected graph --focus output:\n%s", gf)
	}
	r.reject("spec not found", "specgate", "graph", "--focus", "nonexistent")
}


