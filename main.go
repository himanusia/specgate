// specgate keeps specifications consistent: stores specs in SQLite, generates .md files, and blocks commits until all affected relations are reviewed.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/term"
)

const guideText = `Rules for agents using specgate:
1. Do not edit files under specs/ directly. Always use specgate commands.
2. Before modifying a spec, run: specgate get <id>
3. Modify a spec with: specgate edit <id> --body "..."
4. Run specgate pending and review every listed relation:
   - If the target spec needs changes: edit it, then run specgate check <from> <to> --result updated --reason "..."
   - If no change is needed: run specgate check <from> <to> --result unchanged --reason "..."
5. Repeat until specgate pending is empty, then commit. Never use git commit --no-verify.
6. Before editing code, run: specgate why <path>. It lists the specs that file implements.
   If the behavior changes, edit the spec first. After editing code or a traced spec, run:
   specgate check <id> --result updated|unchanged --reason "..."
   A new file under a covered folder must be linked with: specgate trace <id> <path>
7. If verify reports a stale artifact, run specgate build <name>. Never edit generated files by hand.
8. If specgate blocks editing a spec a second time before commit, stop and ask a human.
9. New specs and their relations must be approved by a human before saving with --yes.
10. When a number or name is repeated across files, register it with specgate fact <spec> <name> --source <file> --match '<regex>' --says '<text with {}>' and run specgate facts or specgate fact <name> --fix when the source changes.
`

const helpText = `specgate <command>

  init                                    initialize specs/ and install Git hooks
  add <id> --group G --title T --body B [--owner O] [--to a,b] [--from c,d] [--both e,f] --yes
  import <file.json> --yes                import multiple specs at once
  edit <id> [--body B] [--title T] [--group G] [--owner O] [--human]
  rm <id>                                 delete a spec (only if it has no relations)
  link <from> <to> [--both]               when <from> changes, <to> must be checked
  unlink <from> <to> --reason R [--by B]  remove relation and log reason
  list [--group G] [--prefix P] [--json]  list specs with optional filters
  get <id> [--json] | pending [--json]    inspect a spec or pending relations
  check <from> <to> --result updated|unchanged --reason R [--by B]
  trace <id> <pattern[,pattern]>          link a spec to its implementation files (*, **, dir/)
  untrace <id> <pattern> --reason R       remove a file link and log the reason
  check <id> --result updated|unchanged --reason R   check a spec against its traced files
  why <path> [--json]                     show which specs and artifacts a file belongs to
  cover <pattern> [--remove]              require every matching file to belong to a spec
  coverage [--json]                       count files per spec and list files without one
  artifact <name> --out A --in B --cmd C  register generated files (--remove to drop)
  build <name>                            run an artifact's command and record its inputs and outputs
  canvas <file.canvas> [--remove]         keep an Obsidian canvas in sync with the spec graph
  fact <spec> <name> --source F --match R [--scale N] --says S [--in P] [--except P]
  fact <name> --fix | --remove --reason R rewrite stale copies or remove a fact
  facts [--json]                          list facts and every place that repeats them
  verify [--staged]                       check all consistency rules (used by hooks and CI)
  merge [--pick id=ours,id2=theirs]       resolve specs/ conflicts during git merge
  graph [--group G] [--prefix P] [--focus ID]  print spec graph in Mermaid format
  guide                                   print rules for LLM agents

Groups: functional, interface, data, quality, constraint
Use --body "-" to read from stdin. Reference another spec in the body with [[id]].
`

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
var refPattern = regexp.MustCompile(`\[\[([^\[\]]+)\]\]`)
var validGroups = []string{"functional", "interface", "data", "quality", "constraint"}

func fail(f string, a ...any) error { return fmt.Errorf(f, a...) }

// ---- CLI arguments ----

var valueOpts = map[string]bool{
	"group": true, "title": true, "body": true, "owner": true,
	"to": true, "from": true, "both": false, "reason": true, "result": true, "by": true, "pick": true,
	"prefix": true, "focus": true, "out": true, "in": true, "cmd": true,
	"source": true, "match": true, "scale": true, "says": true, "except": true,
}
var flagOpts = map[string]bool{
	"yes": true, "json": true, "staged": true, "human": true, "both": true, "remove": true, "fix": true,
}

type args struct {
	pos   []string
	o     map[string]string
	multi map[string][]string
}

func (a args) has(k string) bool { _, ok := a.o[k]; return ok }

func parseArgs(cmd string, in []string) (args, error) {
	a := args{o: map[string]string{}, multi: map[string][]string{}}
	for i := 0; i < len(in); i++ {
		s := in[i]
		if !strings.HasPrefix(s, "--") {
			a.pos = append(a.pos, s)
			continue
		}
		k, v, hasEq := strings.Cut(s[2:], "=")
		takesVal := valueOpts[k] || (k == "both" && cmd == "add")
		switch {
		case takesVal && !hasEq:
			if i+1 >= len(in) {
				return a, fail("--%s requires a value", k)
			}
			i++
			v = in[i]
		case !takesVal && !flagOpts[k]:
			return a, fail("unknown option: --%s", k)
		}
		a.o[k] = v
		a.multi[k] = append(a.multi[k], v)
	}
	if a.o["body"] == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return a, err
		}
		a.o["body"] = string(b)
	}
	return a, nil
}

func splitCSV(s string) (r []string) {
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			r = append(r, x)
		}
	}
	return
}

// ---- Git helpers ----

func git(a ...string) (string, error) {
	c := exec.Command("git", a...)
	var e strings.Builder
	c.Stderr = &e
	b, err := c.Output()
	if err != nil {
		return "", fail("git %s: %s", a[0], strings.TrimSpace(e.String()))
	}
	return string(b), nil
}

func gitHead() string {
	h, err := git("rev-parse", "-q", "--verify", "HEAD")
	if err != nil {
		return "empty"
	}
	return strings.TrimSpace(h)
}

// gitStore reads spec.db from a Git ref such as "HEAD", ":", or ":2". Returns nil if absent.
func gitStore(ref string) (*Store, error) {
	name := ref + ":specs/spec.db"
	if ref == ":" { // index (staged content)
		name = ":specs/spec.db"
	}
	if _, err := git("cat-file", "-e", name); err != nil {
		return nil, nil
	}
	s, err := git("cat-file", "blob", name)
	if err != nil {
		return nil, err
	}
	d, err := os.MkdirTemp("", "specgate")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(d)
	p := filepath.Join(d, "spec.db")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		return nil, err
	}
	return loadDB(p)
}

// ---- edit limit: at most once per spec until next commit ----

type session struct {
	Head  string         `json:"head"`
	Edits map[string]int `json:"edits"`
}

func sessionFile() (string, error) {
	p, err := git("rev-parse", "--git-path", "specgate-session.json")
	return strings.TrimSpace(p), err
}

func loadSession() (session, error) {
	s := session{Head: gitHead(), Edits: map[string]int{}}
	p, err := sessionFile()
	if err != nil {
		return s, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	var prev session
	if err := json.Unmarshal(b, &prev); err != nil {
		return s, fail("corrupted session file (%s): %v", p, err)
	}
	if prev.Head == s.Head && prev.Edits != nil {
		return prev, nil
	}
	return s, nil
}

func (s session) save() error {
	p, err := sessionFile()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(s)
	return os.WriteFile(p, b, 0o644)
}

func confirmHuman(id string) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return fail("--human must be run interactively by a human in a terminal")
	}
	fmt.Printf("Spec %s was already edited since the last commit. Type %s to continue: ", id, id)
	t, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if strings.TrimSpace(t) != id {
		return fail("cancelled")
	}
	return nil
}

// ---- consistency rules ----

func version(s Spec) string {
	b, _ := json.Marshal([]string{s.ID, s.Group, s.Title, s.Body})
	return fmt.Sprintf("%x", sha256.Sum256(b))[:12]
}

func orderPair(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

// pairs returns each connected spec pair and its source spec(s) (1 for one-way, 2 for bidirectional).
func (d *Store) pairs() (keys [][2]string, sources map[[2]string][]string) {
	sources = map[[2]string][]string{}
	for _, r := range d.Relations {
		k := orderPair(r.From, r.To)
		if sources[k] == nil {
			keys = append(keys, k)
		}
		sources[k] = append(sources[k], r.From)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+" "+keys[i][1] < keys[j][0]+" "+keys[j][1] })
	return
}

func (d *Store) isReviewed(k [2]string, sources []string) bool {
	c, ok := d.Reviews[k]
	if !ok {
		return false
	}
	for _, x := range sources {
		v := c.VerA
		if x == k[1] {
			v = c.VerB
		}
		if version(d.Specs[x]) != v {
			return false
		}
	}
	return true
}

type Pending struct {
	From          string `json:"from"`
	To            string `json:"to"`
	Bidirectional bool   `json:"bidirectional"`
}

func (d *Store) pending() []Pending {
	r := []Pending{}
	keys, sources := d.pairs()
	for _, k := range keys {
		if d.isReviewed(k, sources[k]) {
			continue
		}
		from := sources[k][0]
		if c, ok := d.Reviews[k]; ok && len(sources[k]) == 2 {
			if version(d.Specs[k[0]]) == c.VerA {
				from = k[1]
			} else {
				from = k[0]
			}
		}
		to := k[0]
		if from == k[0] {
			to = k[1]
		}
		r = append(r, Pending{from, to, len(sources[k]) == 2})
	}
	return r
}

// problems evaluates all four consistency rules. md holds the actual .md files present.
func (d *Store) problems(md map[string]string) (m []string) {
	for _, r := range d.Relations {
		for _, x := range []string{r.From, r.To} {
			if _, ok := d.Specs[x]; !ok {
				m = append(m, "relation points to missing spec: "+r.From+" -> "+r.To)
			}
		}
	}
	m = append(m, d.refProblems(d.ids(), false)...)
	for _, p := range d.pending() {
		m = append(m, "unchecked relation: "+p.From+" -> "+p.To)
	}
	expected := d.markdown()
	names := map[string]bool{}
	for n := range expected {
		names[n] = true
	}
	for n := range md {
		names[n] = true
	}
	var all []string
	for n := range names {
		all = append(all, n)
	}
	sort.Strings(all)
	for _, n := range all {
		exp, okExp := expected[n]
		got, okGot := md[n]
		switch {
		case !okExp:
			m = append(m, "unknown file: specs/"+n)
		case !okGot:
			m = append(m, "missing file: specs/"+n)
		case exp != got:
			m = append(m, "specs/"+n+" differs from spec.db (edited manually?)")
		}
	}
	return
}

func isValidGroup(g string) bool {
	for _, x := range validGroups {
		if x == g {
			return true
		}
	}
	return false
}

func (d *Store) refProblems(ids []string, withHint bool) (m []string) {
	rel := map[Relation]bool{}
	for _, r := range d.Relations {
		rel[r] = true
	}
	for _, id := range ids {
		s, ok := d.Specs[id]
		if !ok {
			continue
		}
		seen := map[string]bool{}
		for _, t := range refPattern.FindAllStringSubmatch(s.Body, -1) {
			x := t[1]
			if x == id || seen[x] {
				continue
			}
			seen[x] = true
			if _, exists := d.Specs[x]; !exists {
				m = append(m, id+" references missing spec: "+x)
			} else if !rel[Relation{x, id}] {
				msg := id + " references " + x + " but relation " + x + " -> " + id + " is missing"
				if withHint {
					msg += fmt.Sprintf(" (add %q to %q's relations or run: specgate link %s %s)", id, x, x, id)
				}
				m = append(m, msg)
			}
		}
	}
	return
}

func (d *Store) filterIDs(group, prefix, focus string) ([]string, error) {
	if group != "" && !isValidGroup(group) {
		return nil, fail("invalid group %q: choose from %s", group, strings.Join(validGroups, ", "))
	}
	var allowed map[string]bool
	if focus != "" {
		if _, err := d.spec(focus); err != nil {
			return nil, err
		}
		allowed = map[string]bool{focus: true}
		for _, r := range d.Relations {
			if r.From == focus {
				allowed[r.To] = true
			} else if r.To == focus {
				allowed[r.From] = true
			}
		}
	}
	var out []string
	for _, id := range d.ids() {
		if allowed != nil && !allowed[id] {
			continue
		}
		if group != "" && d.Specs[id].Group != group {
			continue
		}
		if prefix != "" && !strings.HasPrefix(id, prefix) {
			continue
		}
		out = append(out, id)
	}
	return out, nil
}

func (d *Store) ids() (r []string) {
	for i := range d.Specs {
		r = append(r, i)
	}
	sort.Strings(r)
	return
}

func (d *Store) spec(id string) (Spec, error) {
	s, ok := d.Specs[id]
	if !ok {
		return s, fail("spec not found: %s", id)
	}
	return s, nil
}

// ---- Markdown generation ----

func (d *Store) markdown() map[string]string {
	r := map[string]string{}
	for _, id := range d.ids() {
		s := d.Specs[id]
		var b strings.Builder
		t, _ := json.Marshal(s.Title)
		o, _ := json.Marshal(s.Owner)
		fmt.Fprintf(&b, "---\nid: %s\ngroup: %s\ntitle: %s\nowner: %s\n---\n<!-- Generated by specgate. Do not edit directly. -->\n\n# %s\n\n%s\n", id, s.Group, t, o, s.Title, strings.TrimSpace(s.Body))
		first := true
		for _, x := range d.Relations {
			if x.From == id {
				if first {
					b.WriteString("\n## Check when changed\n\n")
					first = false
				}
				fmt.Fprintf(&b, "- [%s](%s.md)\n", x.To, x.To)
			}
		}
		if p := d.patternsOf(id); len(p) > 0 {
			b.WriteString("\n## Files\n\n- `" + strings.Join(p, "`\n- `") + "`\n")
		}
		r[id+".md"] = b.String()
	}
	cell := strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")
	var b strings.Builder
	b.WriteString("<!-- Generated by specgate. Do not edit directly. -->\n\n# Review Log\n\n| Relation | Result | Reason | By | Date | Versions |\n|---|---|---|---|---|---|\n")
	keys, _ := d.pairs()
	for _, k := range keys {
		if c, ok := d.Reviews[k]; ok {
			fmt.Fprintf(&b, "| %s, %s | %s | %s | %s | %s | %s, %s |\n", k[0], k[1], c.Result, cell.Replace(c.Reason), cell.Replace(c.By), c.Date, c.VerA, c.VerB)
		}
	}
	if len(d.TraceReviews) > 0 {
		b.WriteString("\n## File Checks\n\n| Spec | Result | Reason | By | Date | Version |\n|---|---|---|---|---|---|\n")
		for _, id := range d.ids() {
			if c, ok := d.TraceReviews[id]; ok {
				fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", id, c.Result, cell.Replace(c.Reason), cell.Replace(c.By), c.Date, c.Ver)
			}
		}
	}
	if len(d.Unlinked) > 0 {
		b.WriteString("\n## Removed Relations\n\n| Relation | Reason | By | Date |\n|---|---|---|---|\n")
		for _, l := range d.Unlinked {
			fmt.Fprintf(&b, "| %s -> %s | %s | %s | %s |\n", l.From, l.To, cell.Replace(l.Reason), cell.Replace(l.By), l.Date)
		}
	}
	r["CHECKS.md"] = b.String()
	return r
}

func workMarkdown() (map[string]string, error) {
	r := map[string]string{}
	if _, err := os.Stat("specs"); errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	err := filepath.WalkDir("specs", func(p string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() || !strings.HasSuffix(p, ".md") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("specs", p)
		if err != nil {
			return err
		}
		r[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	return r, err
}

func stagedMarkdown() (map[string]string, error) {
	r := map[string]string{}
	s, err := git("ls-files", "-z", "--", "specs")
	if err != nil {
		return nil, err
	}
	for _, p := range strings.Split(s, "\x00") {
		if strings.HasSuffix(p, ".md") {
			t, err := git("cat-file", "blob", ":"+p)
			if err != nil {
				return nil, err
			}
			r[strings.TrimPrefix(p, "specs/")] = t
		}
	}
	return r, nil
}

// ---- commands ----

func reviewer(a args) string {
	if a.o["by"] != "" {
		return a.o["by"]
	}
	n, _ := git("config", "user.name")
	if n = strings.TrimSpace(n); n != "" {
		return n
	}
	return "unknown"
}

func today() string { return time.Now().Format("2006-01-02") }

func validateSpec(s Spec) error {
	if s.ID == "checks" { // conflicts with CHECKS.md on case-insensitive filesystems
		return fail("id 'checks' is reserved by specgate")
	}
	if !idPattern.MatchString(s.ID) {
		return fail("invalid id %q: use lowercase letters, digits, and hyphens", s.ID)
	}
	ok := false
	for _, g := range validGroups {
		ok = ok || g == s.Group
	}
	if !ok {
		return fail("invalid group %q: choose from %s", s.Group, strings.Join(validGroups, ", "))
	}
	if strings.TrimSpace(s.Title) == "" || strings.ContainsAny(s.Title, "\r\n") {
		return fail("title for %s must be a single non-empty line", s.ID)
	}
	if strings.TrimSpace(s.Body) == "" {
		return fail("body for %s cannot be empty", s.ID)
	}
	return nil
}

func (d *Store) addRelation(from, to string) error {
	if from == to {
		return fail("a spec cannot relate to itself: %s", from)
	}
	for _, x := range []string{from, to} {
		if _, err := d.spec(x); err != nil {
			return err
		}
	}
	for _, r := range d.Relations {
		if r.From == from && r.To == to {
			return nil
		}
	}
	d.Relations = append(d.Relations, Relation{from, to})
	delete(d.Reviews, orderPair(from, to)) // new relation must be reviewed
	d.normalize()
	return nil
}

type importPayload struct {
	Specs []struct {
		Spec
		Relations []string `json:"relations"`
	} `json:"specs"`
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

// printPending reports open relations and file checks, and whether there are any.
func printPending(d *Store) (bool, error) {
	files := []FilePending{}
	if len(d.Traces) > 0 {
		t, err := workTree(d.allPatterns())
		if err != nil {
			return false, err
		}
		files = d.pendingFiles(t)
	}
	p := d.pending()
	if len(p)+len(files) == 0 {
		fmt.Println("All relations reviewed.")
		return false, nil
	}
	if len(p) > 0 {
		fmt.Printf("%d pending relation(s):\n", len(p))
	}
	for _, x := range p {
		arrow := "->"
		if x.Bidirectional {
			arrow = "<->"
		}
		fmt.Printf("  %s %s %s\n", x.From, arrow, x.To)
	}
	if len(files) > 0 {
		fmt.Printf("%d pending file check(s):\n", len(files))
		for _, x := range files {
			fmt.Println("  " + x.String())
		}
	}
	return true, nil
}

func run(in []string) error {
	if len(in) == 0 || in[0] == "help" || in[0] == "--help" || in[0] == "-h" {
		fmt.Print(helpText)
		return nil
	}
	if in[0] == "guide" {
		fmt.Print(guideText)
		return nil
	}
	cmd := in[0]
	a, err := parseArgs(cmd, in[1:])
	if err != nil {
		return err
	}
	arity := map[string]int{
		"add": 1, "import": 1, "edit": 1, "rm": 1, "get": 1,
		"link": 2, "unlink": 2, "check": 2,
		"trace": 2, "untrace": 2, "why": 1, "cover": 1, "coverage": 0, "artifact": 1, "build": 1, "canvas": 1,
		"fact": 2, "facts": 0,
		"init": 0, "list": 0, "pending": 0, "verify": 0, "merge": 0, "graph": 0,
	}
	n, ok := arity[cmd]
	if !ok {
		return fail("unknown command: %s (run: specgate help)", cmd)
	}
	factSingle := cmd == "fact" && len(a.pos) == 1 && (a.has("remove") || a.has("fix"))
	if len(a.pos) != n && !(cmd == "check" && len(a.pos) == 1) && !factSingle {
		return fail("%s expects %d argument(s), got %d (run: specgate help)", cmd, n, len(a.pos))
	}
	if cmd == "import" { // resolve path before chdir to repo root
		if a.pos[0], err = filepath.Abs(a.pos[0]); err != nil {
			return err
		}
	}
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return fail("must be run inside a Git repository")
	}
	if err := os.Chdir(strings.TrimSpace(root)); err != nil {
		return err
	}
	switch cmd {
	case "init":
		return cmdInit()
	case "merge":
		return cmdMerge(a.o["pick"])
	case "verify":
		return cmdVerify(a.has("staged"))
	}
	if _, err := os.Stat(dbFile); err != nil {
		return fail("specs/spec.db not found; run: specgate init")
	}
	d, err := loadDB(dbFile)
	if err != nil {
		return err
	}
	switch cmd {
	case "list":
		ids, err := d.filterIDs(a.o["group"], a.o["prefix"], "")
		if err != nil {
			return err
		}
		if a.has("json") {
			r := []Spec{}
			for _, id := range ids {
				r = append(r, d.Specs[id])
			}
			return printJSON(r)
		}
		for _, g := range validGroups {
			for _, id := range ids {
				if s := d.Specs[id]; s.Group == g {
					fmt.Printf("%-11s %-28s %s\n", g, id, s.Title)
				}
			}
		}
		return nil
	case "pending":
		if a.has("json") {
			t, err := workTree(d.allPatterns())
			if err != nil {
				return err
			}
			return printJSON(struct {
				Relations []Pending     `json:"relations"`
				Files     []FilePending `json:"files"`
			}{d.pending(), d.pendingFiles(t)})
		}
		_, err := printPending(d)
		return err
	case "why":
		return cmdWhy(d, a)
	case "coverage":
		return cmdCoverage(d, a)
	case "facts":
		return cmdFacts(d, a)
	case "fact":
		if a.has("fix") {
			return cmdFactFix(d, a.pos[0])
		}
	case "graph":
		ids, err := d.filterIDs(a.o["group"], a.o["prefix"], a.o["focus"])
		if err != nil {
			return err
		}
		fmt.Println("flowchart LR")
		idx := map[string]int{}
		for i, id := range ids {
			idx[id] = i
			fmt.Printf("  n%d[\"%s\"]\n", i, strings.ReplaceAll(d.Specs[id].Title, "\"", "#quot;"))
		}
		keys, sources := d.pairs()
		for _, k := range keys {
			if _, ok0 := idx[k[0]]; !ok0 {
				continue
			}
			if _, ok1 := idx[k[1]]; !ok1 {
				continue
			}
			x, y, edge := sources[k][0], k[1], "-->"
			if x == k[1] {
				y = k[0]
			}
			if len(sources[k]) == 2 {
				edge = "<-->"
			}
			if !d.isReviewed(k, sources[k]) {
				edge += "|unchecked|"
			}
			fmt.Printf("  n%d %s n%d\n", idx[x], edge, idx[y])
		}
		return nil
	case "get":
		return cmdGet(d, a)
	}

	// Write commands: refuse if .md files were edited manually so edits are never silently overwritten.
	md, err := workMarkdown()
	if err != nil {
		return err
	}
	expected := d.markdown()
	for n, got := range md {
		if exp, ok := expected[n]; !ok || exp != got {
			return fail("specs/%s differs from spec.db; restore it with git restore or move the file first", n)
		}
	}
	afterWrite := func() error { return nil }
	switch cmd {
	case "add", "import":
		var payload importPayload
		if cmd == "import" {
			b, err := os.ReadFile(a.pos[0])
			if err != nil {
				return err
			}
			dec := json.NewDecoder(strings.NewReader(string(b)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&payload); err != nil {
				return fail("invalid JSON: %v", err)
			}
		} else {
			payload.Specs = append(payload.Specs, struct {
				Spec
				Relations []string `json:"relations"`
			}{
				Spec:      Spec{a.pos[0], a.o["group"], a.o["title"], a.o["body"], a.o["owner"]},
				Relations: append(splitCSV(a.o["to"]), splitCSV(a.o["both"])...),
			})
		}
		if len(payload.Specs) == 0 {
			return fail("no specs provided")
		}
		added := map[string]bool{}
		for _, s := range payload.Specs {
			if err := validateSpec(s.Spec); err != nil {
				return err
			}
			if _, exists := d.Specs[s.ID]; exists {
				return fail("spec already exists: %s", s.ID)
			}
			s.Spec.Body = strings.TrimSpace(s.Spec.Body)
			d.Specs[s.ID] = s.Spec
			added[s.ID] = true
		}
		for _, s := range payload.Specs {
			for _, dst := range s.Relations {
				if err := d.addRelation(s.ID, dst); err != nil {
					return err
				}
			}
		}
		for _, x := range append(splitCSV(a.o["from"]), splitCSV(a.o["both"])...) {
			if err := d.addRelation(x, a.pos[0]); err != nil {
				return err
			}
		}
		var addedIDs []string
		for _, s := range payload.Specs {
			addedIDs = append(addedIDs, s.ID)
		}
		refErrs := d.refProblems(addedIDs, true)
		if cmd == "import" && len(refErrs) > 0 {
			return fail("invalid references in import:\n  %s", strings.Join(refErrs, "\n  "))
		}
		for _, s := range payload.Specs {
			fmt.Printf("%s (%s): %s\n", s.ID, s.Group, s.Title)
			for _, r := range d.Relations {
				if r.From == s.ID {
					fmt.Printf("  -> %s\n", r.To)
				} else if r.To == s.ID && !added[r.From] {
					fmt.Printf("  <- %s\n", r.From)
				}
			}
		}
		for _, w := range refErrs {
			fmt.Printf("Warning: %s\n", w)
		}
		if !a.has("yes") {
			fmt.Println("\nNot saved (dry run). After human approval, re-run with --yes.")
			return nil
		}
		// Relations between specs imported together are approved as a consistent baseline.
		keys, _ := d.pairs()
		for _, k := range keys {
			if added[k[0]] && added[k[1]] {
				d.Reviews[k] = Review{version(d.Specs[k[0]]), version(d.Specs[k[1]]), "initial", "imported together", reviewer(a), today()}
			}
		}
	case "edit":
		id := a.pos[0]
		s, err := d.spec(id)
		if err != nil {
			return err
		}
		prev := s
		for k, dst := range map[string]*string{"body": &s.Body, "title": &s.Title, "group": &s.Group, "owner": &s.Owner} {
			if v, ok := a.o[k]; ok {
				*dst = strings.TrimSpace(v)
			}
		}
		if err := validateSpec(s); err != nil {
			return err
		}
		if s == prev {
			fmt.Println("No changes.")
			return nil
		}
		if version(s) != version(prev) {
			se, err := loadSession()
			if err != nil {
				return err
			}
			// If content matches HEAD, any previous edit in this session was reverted or on another branch.
			h, err := gitStore("HEAD")
			if err != nil {
				return err
			}
			if h != nil {
				if x, ok := h.Specs[id]; ok && version(x) == version(prev) {
					delete(se.Edits, id)
				}
			}
			if se.Edits[id] > 0 {
				if !a.has("human") {
					return fail("%s was already edited once since the last commit; stop and ask a human (specgate edit %s --human)", id, id)
				}
				if err := confirmHuman(id); err != nil {
					return err
				}
			}
			se.Edits[id]++
			afterWrite = se.save
		}
		d.Specs[id] = s
		for _, w := range d.refProblems([]string{id}, true) {
			fmt.Printf("Warning: %s\n", w)
		}
	case "rm":
		id := a.pos[0]
		if _, err := d.spec(id); err != nil {
			return err
		}
		for _, r := range d.Relations {
			if r.From == id || r.To == id {
				return fail("%s still has relation %s -> %s; unlink it first", id, r.From, r.To)
			}
		}
		if p := d.patternsOf(id); len(p) > 0 {
			return fail("%s still has traced files (%s); untrace them first", id, strings.Join(p, ", "))
		}
		if f := d.factsOf(id); len(f) > 0 {
			return fail("%s still owns facts (%s); remove them first", id, strings.Join(f, ", "))
		}
		delete(d.Specs, id)
	case "fact":
		if err := cmdFact(d, a); err != nil {
			return err
		}
	case "trace":
		if err := cmdTrace(d, a); err != nil {
			return err
		}
	case "untrace":
		if err := cmdUntrace(d, a); err != nil {
			return err
		}
	case "artifact":
		if err := cmdArtifact(d, a); err != nil {
			return err
		}
	case "build":
		if err := cmdBuild(d, a.pos[0]); err != nil {
			return err
		}
	case "cover", "canvas":
		p, err := cleanPattern(a.pos[0])
		if err != nil {
			return err
		}
		list := &d.Covers
		if cmd == "canvas" {
			list = &d.Canvases
			if !strings.HasSuffix(p, ".canvas") || strings.ContainsAny(p, "*?") {
				return fail("canvas must be one .canvas file")
			}
		}
		if !a.has("remove") {
			*list = appendUnique(*list, p)
		} else if kept, ok := without(*list, p); ok {
			*list = kept
		} else {
			return fail("%s not found: %s", cmd, p)
		}
	case "link":
		if err := d.addRelation(a.pos[0], a.pos[1]); err != nil {
			return err
		}
		if a.has("both") {
			if err := d.addRelation(a.pos[1], a.pos[0]); err != nil {
				return err
			}
		}
	case "unlink":
		if strings.TrimSpace(a.o["reason"]) == "" {
			return fail("--reason is required")
		}
		var kept []Relation
		for _, r := range d.Relations {
			if r != (Relation{a.pos[0], a.pos[1]}) {
				kept = append(kept, r)
			}
		}
		if len(kept) == len(d.Relations) {
			return fail("relation not found: %s -> %s", a.pos[0], a.pos[1])
		}
		d.Relations = kept
		d.Unlinked = append(d.Unlinked, Unlinked{a.pos[0], a.pos[1], strings.TrimSpace(a.o["reason"]), reviewer(a), today()})
		d.normalize()
	case "check":
		check := cmdCheck
		if len(a.pos) == 1 {
			check = cmdCheckFiles
		}
		if err := check(d, a); err != nil {
			return err
		}
	}
	if err := writeStore(d); err != nil {
		return err
	}
	if err := afterWrite(); err != nil {
		return err
	}
	_, err = printPending(d)
	return err
}

func cmdCheck(d *Store, a args) error {
	from, to := a.pos[0], a.pos[1]
	hasDir, hasRev := false, false
	for _, r := range d.Relations {
		if r.From == from && r.To == to {
			hasDir = true
		}
		if r.From == to && r.To == from {
			hasRev = true
		}
	}
	if !hasDir {
		if hasRev {
			return fail("relation not found: %s -> %s (existing relation is %s -> %s)", from, to, to, from)
		}
		return fail("relation not found: %s -> %s", from, to)
	}
	k := orderPair(from, to)
	_, sources := d.pairs()
	if strings.TrimSpace(a.o["reason"]) == "" {
		return fail("--reason is required")
	}
	if d.isReviewed(k, sources[k]) {
		return fail("relation already reviewed for the latest version")
	}
	prev, wasReviewed := d.Reviews[k]
	if wasReviewed {
		vFrom := prev.VerA
		if from == k[1] {
			vFrom = prev.VerB
		}
		if version(d.Specs[from]) == vFrom {
			return fail("%s has not changed since the last review; use direction %s -> %s", from, to, from)
		}
	}
	switch a.o["result"] {
	case "unchanged":
	case "updated":
		if wasReviewed {
			vTo := prev.VerA
			if to == k[1] {
				vTo = prev.VerB
			}
			if version(d.Specs[to]) == vTo {
				return fail("%s has not been modified since the last review", to)
			}
		}
		h, err := gitStore("HEAD")
		if err != nil {
			return err
		}
		if h != nil {
			if s, ok := h.Specs[to]; ok && version(s) == version(d.Specs[to]) {
				return fail("%s has not been modified since the last commit", to)
			}
		}
	default:
		return fail("--result must be updated or unchanged")
	}
	d.Reviews[k] = Review{version(d.Specs[k[0]]), version(d.Specs[k[1]]), a.o["result"], strings.TrimSpace(a.o["reason"]), reviewer(a), today()}
	return nil
}

func cmdGet(d *Store, a args) error {
	s, err := d.spec(a.pos[0])
	if err != nil {
		return err
	}
	type related struct {
		Spec
		Direction string `json:"direction"`
		Status    string `json:"status"`
	}
	out := struct {
		Spec    Spec      `json:"spec"`
		Version string    `json:"version"`
		Related []related `json:"related"`
		History []string  `json:"history"`
	}{Spec: s, Version: version(s), Related: []related{}, History: []string{}}
	keys, sources := d.pairs()
	for _, k := range keys {
		if k[0] != s.ID && k[1] != s.ID {
			continue
		}
		other := k[0]
		if other == s.ID {
			other = k[1]
		}
		rel := related{Spec: d.Specs[other], Direction: "check when " + sources[k][0] + " changes", Status: "unchecked"}
		if len(sources[k]) == 2 {
			rel.Direction = "bidirectional"
		}
		if d.isReviewed(k, sources[k]) {
			rel.Status = "reviewed"
		}
		out.Related = append(out.Related, rel)
	}
	if gitHead() != "empty" {
		r, err := git("log", "--date=short", "--format=%ad %an: %s", "--", "specs/"+s.ID+".md")
		if err != nil {
			return err
		}
		if r = strings.TrimSpace(r); r != "" {
			out.History = strings.Split(r, "\n")
		}
	}
	if a.has("json") {
		return printJSON(out)
	}
	fmt.Printf("# %s (%s, %s)\n\n%s\n\n## Related specs\n", s.Title, s.ID, s.Group, s.Body)
	for _, t := range out.Related {
		fmt.Printf("\n### %s (%s)\n%s, %s\n\n%s\n", t.Title, t.ID, t.Direction, t.Status, t.Body)
	}
	fmt.Printf("\n## History\n\n%s\n", strings.Join(out.History, "\n"))
	return nil
}

func cmdVerify(staged bool) error {
	var d *Store
	var md map[string]string
	var err error
	if staged {
		d, err = gitStore(":")
		if err == nil {
			md, err = stagedMarkdown()
		}
	} else {
		if _, e := os.Stat(dbFile); e == nil {
			d, err = loadDB(dbFile)
		}
		if err == nil {
			md, err = workMarkdown()
		}
	}
	if err != nil {
		return err
	}
	if d == nil {
		if h, _ := gitStore("HEAD"); h != nil || len(md) > 0 {
			return fail("REJECTED\n  specs/spec.db is missing")
		}
		return nil
	}
	m := d.problems(md)
	if d.usesTraces() {
		t, err := indexTree()
		if !staged {
			t, err = workTree(d.allPatterns())
		}
		if err != nil {
			return err
		}
		m = append(m, d.treeProblems(t)...)
	}
	if d.usesFacts() {
		ft, err := trackedTree(staged)
		if err != nil {
			return err
		}
		m = append(m, d.factProblems(ft)...)
	}
	if len(m) > 0 {
		return fail("REJECTED\n  %s", strings.Join(m, "\n  "))
	}
	fmt.Println("PASSED: all specs are consistent.")
	return nil
}

const hookMarker = "# specgate"
const hookScript = hookMarker + `
if command -v specgate >/dev/null 2>&1; then specgate verify --staged || exit 1
elif [ -x node_modules/.bin/specgate ]; then node_modules/.bin/specgate verify --staged || exit 1
else echo "specgate is not installed; commit blocked" >&2; exit 1; fi
`

func cmdInit() error {
	if _, err := os.Stat(dbFile); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll("specs", 0o755); err != nil {
			return err
		}
		md, err := workMarkdown()
		if err != nil {
			return err
		}
		if len(md) > 0 {
			return fail("specs/ already contains .md files; move them out first, then import via specgate import")
		}
		if err := writeStore(emptyStore()); err != nil {
			return err
		}
		fmt.Println("Created specs/spec.db.")
	}
	dir, err := git("rev-parse", "--git-path", "hooks")
	if err != nil {
		return err
	}
	dir = strings.TrimSpace(dir)
	// Husky v9 sets core.hooksPath to .husky/_ (generated/untracked shims);
	// tracked project hooks live one directory up in .husky/.
	isHusky := filepath.Base(dir) == "_" && filepath.Base(filepath.Dir(dir)) == ".husky"
	if isHusky {
		dir = filepath.Dir(dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, n := range []string{"pre-commit", "pre-merge-commit"} {
		p := filepath.Join(dir, n)
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		existing := string(b)
		switch {
		case strings.Contains(existing, hookMarker):
			continue
		case existing == "":
			if isHusky {
				existing = hookScript
			} else {
				existing = "#!/bin/sh\n" + hookScript
			}
		default: // keep existing shell hook running after specgate verification
			firstLine, rest, _ := strings.Cut(existing, "\n")
			if regexp.MustCompile(`^#!.*\b(sh|bash|zsh|dash)\b`).MatchString(firstLine) {
				existing = firstLine + "\n" + hookScript + rest
			} else if isHusky && !strings.HasPrefix(firstLine, "#!") {
				// Husky v9 hooks are plain shell scripts without a shebang line.
				existing = hookScript + existing
			} else {
				fmt.Printf("%s already exists and is not a shell script. Add manually: specgate verify --staged\n", p)
				continue
			}
		}
		if err := os.WriteFile(p, []byte(existing), 0o755); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return err
		}
		fmt.Println("Installed hook:", p)
	}
	fmt.Println("Ready. Print agent rules with: specgate guide")
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
