package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Trace links a spec to the repository files that implement it.
type Trace struct{ Spec, Pattern string }

// TraceReview records that a spec at version Ver was checked against the file contents in Store.Stamps.
type TraceReview struct{ Ver, Result, Reason, By, Date string }

// Artifact is a set of files generated from other files by Cmd.
type Artifact struct{ Outputs, Inputs, Cmd string }

// Stamps maps {owner, path} to the Git blob hash seen at the last review or build.
// Owners are "spec:<id>", "in:<artifact>", and "out:<artifact>".
type Stamps map[[2]string]string

const traceSchema = `
CREATE TABLE trace (
  spec TEXT NOT NULL REFERENCES spec(id),
  pattern TEXT NOT NULL CHECK (pattern <> ''),
  PRIMARY KEY (spec, pattern)
) STRICT;
CREATE TABLE trace_review (
  spec TEXT PRIMARY KEY REFERENCES spec(id),
  ver TEXT NOT NULL,
  result TEXT NOT NULL CHECK (result IN ('updated','unchanged')),
  reason TEXT NOT NULL CHECK (reason <> ''),
  reviewer TEXT NOT NULL,
  reviewed_at TEXT NOT NULL
) STRICT;
CREATE TABLE artifact (
  name TEXT PRIMARY KEY,
  outputs TEXT NOT NULL CHECK (outputs <> ''),
  inputs TEXT NOT NULL CHECK (inputs <> ''),
  cmd TEXT NOT NULL CHECK (cmd <> '')
) STRICT;
CREATE TABLE stamp (
  owner TEXT NOT NULL,
  path TEXT NOT NULL,
  blob TEXT NOT NULL,
  PRIMARY KEY (owner, path)
) STRICT;
CREATE TABLE cover (pattern TEXT PRIMARY KEY) STRICT;
CREATE TABLE canvas (path TEXT PRIMARY KEY) STRICT;
PRAGMA user_version = 2;`

func (d *Store) usesTraces() bool {
	return len(d.Traces)+len(d.Artifacts)+len(d.Covers)+len(d.Canvases) > 0
}

// ---- file patterns ----

func cleanPattern(p string) (string, error) {
	p = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(p)), "./")
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, ":") || strings.ContainsAny(p, "\r\n,") {
		return "", fail("invalid file pattern %q: use a path relative to the repository root", p)
	}
	for _, s := range strings.Split(p, "/") {
		if s == ".." {
			return "", fail("invalid file pattern %q: it must stay inside the repository", p)
		}
	}
	return p, nil
}

func cleanPatterns(csv string) ([]string, error) {
	var out []string
	for _, x := range splitCSV(csv) {
		p, err := cleanPattern(x)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, fail("at least one file pattern is required")
	}
	return out, nil
}

var patternCache = map[string]*regexp.Regexp{}

// matches supports * and ? inside one directory, ** across directories, and "dir/" for a whole directory.
func matches(pattern, p string) bool {
	re := patternCache[pattern]
	if re == nil {
		q := pattern
		if strings.HasSuffix(q, "/") {
			q += "**"
		}
		var b strings.Builder
		b.WriteString("^")
		for i := 0; i < len(q); i++ {
			switch {
			case strings.HasPrefix(q[i:], "**/"):
				b.WriteString("(?:.*/)?")
				i += 2
			case strings.HasPrefix(q[i:], "**"):
				b.WriteString(".*")
				i++
			case q[i] == '*':
				b.WriteString("[^/]*")
			case q[i] == '?':
				b.WriteString("[^/]")
			default:
				j := i + 1
				for j < len(q) && q[j] != '*' && q[j] != '?' {
					j++
				}
				b.WriteString(regexp.QuoteMeta(q[i:j]))
				i = j - 1
			}
		}
		re = regexp.MustCompile("(?s)" + b.String() + "$")
		patternCache[pattern] = re
	}
	// The review log changes with every check, so it can never be an input.
	return p != "specs/CHECKS.md" && re.MatchString(p)
}

func matchesAny(patterns []string, p string) bool {
	for _, x := range patterns {
		if matches(x, p) {
			return true
		}
	}
	return false
}

// ---- repository content ----

// Tree is the content being verified: the index for commits, the working tree otherwise.
type Tree struct {
	paths []string
	blobs map[string]string
	read  func(string) ([]byte, error)
}

func (t Tree) match(patterns []string) map[string]string {
	r := map[string]string{}
	for _, p := range t.paths {
		if b, ok := t.blobs[p]; ok && matchesAny(patterns, p) {
			r[p] = b
		}
	}
	return r
}

func (d *Store) allPatterns() (r []string) {
	for _, t := range d.Traces {
		r = append(r, t.Pattern)
	}
	for _, a := range d.Artifacts {
		r = append(append(r, splitCSV(a.Inputs)...), splitCSV(a.Outputs)...)
	}
	return
}

func indexTree() (Tree, error) {
	t := Tree{blobs: map[string]string{}, read: func(p string) ([]byte, error) {
		s, err := git("cat-file", "blob", ":"+p)
		return []byte(s), err
	}}
	s, err := git("ls-files", "-s", "-z")
	if err != nil {
		return t, err
	}
	for _, l := range strings.Split(s, "\x00") {
		meta, p, ok := strings.Cut(l, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || !strings.HasPrefix(f[0], "100") { // regular files only
			continue
		}
		if _, dup := t.blobs[p]; !dup {
			t.paths = append(t.paths, p)
		}
		t.blobs[p] = f[1]
	}
	return t, nil
}

func workTree(patterns []string) (Tree, error) {
	t := Tree{blobs: map[string]string{}, read: func(p string) ([]byte, error) { return os.ReadFile(filepath.FromSlash(p)) }}
	s, err := git("ls-files", "-co", "--exclude-standard", "-z")
	if err != nil {
		return t, err
	}
	seen := map[string]bool{}
	var hash []string
	for _, p := range strings.Split(s, "\x00") {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if i, err := os.Lstat(filepath.FromSlash(p)); err != nil || !i.Mode().IsRegular() {
			continue
		}
		t.paths = append(t.paths, p)
		if matchesAny(patterns, p) {
			hash = append(hash, p)
		}
	}
	// Pass paths as arguments: --stdin-paths cannot represent a newline in a file name.
	for len(hash) > 0 {
		n := min(len(hash), 200)
		out, err := git(append([]string{"hash-object", "--"}, hash[:n]...)...)
		if err != nil {
			return t, err
		}
		blobs := strings.Fields(out)
		if len(blobs) != n {
			return t, fail("git hash-object returned %d hashes for %d files", len(blobs), n)
		}
		for i, b := range blobs {
			t.blobs[hash[i]] = b
		}
		hash = hash[n:]
	}
	return t, nil
}

// ---- drift rules ----

func (d *Store) patternsOf(id string) (r []string) {
	for _, t := range d.Traces {
		if t.Spec == id {
			r = append(r, t.Pattern)
		}
	}
	return
}

// changed lists paths that were added, removed, or modified since owner was stamped.
func (d *Store) changed(owner string, now map[string]string) (r []string) {
	for p, b := range now {
		if d.Stamps[[2]string{owner, p}] != b {
			r = append(r, p)
		}
	}
	for k := range d.Stamps {
		if _, ok := now[k[1]]; k[0] == owner && !ok {
			r = append(r, k[1])
		}
	}
	sort.Strings(r)
	return
}

func (d *Store) stamp(owner string, now map[string]string) {
	d.unstamp(owner)
	for p, b := range now {
		d.Stamps[[2]string{owner, p}] = b
	}
}

func (d *Store) unstamp(owner string) {
	for k := range d.Stamps {
		if k[0] == owner {
			delete(d.Stamps, k)
		}
	}
}

type FilePending struct {
	Spec        string   `json:"spec"`
	SpecChanged bool     `json:"spec_changed"`
	Files       []string `json:"files"`
}

// pendingFiles lists specs whose text or traced files changed since they were last checked together.
func (d *Store) pendingFiles(t Tree) []FilePending {
	r := []FilePending{}
	for _, id := range d.ids() {
		pats := d.patternsOf(id)
		if len(pats) == 0 {
			continue
		}
		c, ok := d.TraceReviews[id]
		x := FilePending{id, !ok || c.Ver != version(d.Specs[id]), d.changed("spec:"+id, t.match(pats))}
		if x.Files == nil {
			x.Files = []string{}
		}
		if x.SpecChanged || len(x.Files) > 0 {
			r = append(r, x)
		}
	}
	return r
}

func shorten(files []string) string {
	if len(files) > 4 {
		return strings.Join(files[:4], ", ") + fmt.Sprintf(", and %d more", len(files)-4)
	}
	return strings.Join(files, ", ")
}

func (x FilePending) String() string {
	switch {
	case x.SpecChanged && len(x.Files) > 0:
		return x.Spec + " and its files changed: " + shorten(x.Files)
	case x.SpecChanged:
		return x.Spec + " changed; check its files"
	}
	return "files of " + x.Spec + " changed: " + shorten(x.Files)
}

func (d *Store) artifactNames() (r []string) {
	for n := range d.Artifacts {
		r = append(r, n)
	}
	sort.Strings(r)
	return
}

func (d *Store) treeProblems(t Tree) (m []string) {
	for _, x := range d.pendingFiles(t) {
		m = append(m, "unchecked files: "+x.String())
	}
	if len(d.Covers) > 0 {
		var pats []string
		for _, x := range d.Traces {
			pats = append(pats, x.Pattern)
		}
		for _, a := range d.Artifacts { // generated files are owned by their artifact
			pats = append(pats, splitCSV(a.Outputs)...)
		}
		for _, p := range t.paths {
			if matchesAny(d.Covers, p) && !matchesAny(pats, p) {
				m = append(m, "file has no spec: "+p)
			}
		}
	}
	for _, n := range d.artifactNames() {
		a := d.Artifacts[n]
		in, out := t.match(splitCSV(a.Inputs)), t.match(splitCSV(a.Outputs))
		if c := d.changed("in:"+n, in); len(c) > 0 {
			m = append(m, fmt.Sprintf("artifact %s is stale (run: specgate build %s): %s", n, n, shorten(c)))
		} else if c := d.changed("out:"+n, out); len(c) > 0 {
			m = append(m, fmt.Sprintf("artifact %s was edited outside its generator (run: specgate build %s): %s", n, n, shorten(c)))
		} else if len(out) == 0 {
			m = append(m, fmt.Sprintf("artifact %s has no output files", n))
		}
	}
	for _, p := range d.Canvases {
		b, err := t.read(p)
		if err != nil {
			m = append(m, "missing canvas: "+p)
			continue
		}
		now, next, err := d.syncCanvas(b)
		if err != nil {
			m = append(m, fmt.Sprintf("canvas %s: %v", p, err))
		} else if !bytes.Equal(now, next) {
			m = append(m, fmt.Sprintf("canvas %s differs from the specs (run: specgate canvas %s)", p, p))
		}
	}
	return
}

// ---- Obsidian canvas ----

var groupColors = map[string]string{"functional": "4", "interface": "5", "data": "3", "quality": "6", "constraint": "1"}

func encodeCanvas(c map[string]any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "\t")
	err := e.Encode(c)
	return b.Bytes(), err
}

func (d *Store) cardText(id string) string {
	s := d.Specs[id]
	t := fmt.Sprintf("## %s\n`%s` · %s\n\n%s", s.Title, id, s.Group, strings.TrimSpace(s.Body))
	if p := d.patternsOf(id); len(p) > 0 {
		t += "\n\n**Files**\n- `" + strings.Join(p, "`\n- `") + "`"
	}
	return t
}

// syncCanvas returns the canvas as it is and as it should be. It owns only nodes and edges whose id
// starts with "sg-"; positions, sizes, colors, and everything drawn by hand are preserved.
func (d *Store) syncCanvas(b []byte) (now, next []byte, err error) {
	c := map[string]any{}
	if len(bytes.TrimSpace(b)) > 0 {
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, nil, fail("invalid JSON: %v", err)
		}
	}
	if c == nil {
		return nil, nil, fail("expected a JSON object")
	}
	if now, err = encodeCanvas(c); err != nil {
		return
	}
	list := func(k string) ([]map[string]any, error) {
		v, ok := c[k]
		if !ok {
			return nil, nil
		}
		raw, ok := v.([]any)
		if !ok {
			return nil, fail("%q must be a list", k)
		}
		var r []map[string]any
		for _, x := range raw {
			o, ok := x.(map[string]any)
			if !ok {
				return nil, fail("%q must contain objects", k)
			}
			r = append(r, o)
		}
		return r, nil
	}
	oldNodes, err := list("nodes")
	if err != nil {
		return nil, nil, err
	}
	oldEdges, err := list("edges")
	if err != nil {
		return nil, nil, err
	}
	num := func(o map[string]any, k string) float64 { f, _ := o[k].(float64); return f }
	nodes, edges, have := []any{}, []any{}, map[string]bool{}
	floor := map[string]float64{} // lowest used y per group column
	bottom := 0.0
	for _, o := range oldNodes {
		id, _ := o["id"].(string)
		if spec, mine := strings.CutPrefix(id, "sg-"); mine {
			if _, ok := d.Specs[spec]; !ok || have[id] {
				continue
			}
			o["type"], o["text"] = "text", d.cardText(spec)
		}
		have[id] = true
		nodes = append(nodes, o)
		bottom = max(bottom, num(o, "y")+num(o, "height")+80)
	}
	for _, id := range d.ids() {
		if have["sg-"+id] {
			continue
		}
		g, text := d.Specs[id].Group, d.cardText(id)
		col := 0
		for i, x := range validGroups {
			if x == g {
				col = i
			}
		}
		if _, ok := floor[g]; !ok {
			floor[g] = bottom
		}
		height := 60.0
		for _, l := range strings.Split(text, "\n") {
			height += 26 * float64(1+len([]rune(l))/52)
		}
		nodes = append(nodes, map[string]any{"id": "sg-" + id, "type": "text", "text": text, "color": groupColors[g],
			"x": float64(col * 720), "y": floor[g], "width": 480.0, "height": height})
		have["sg-"+id] = true
		floor[g] += height + 60
	}
	want := map[string][2]string{}
	var order []string
	for _, r := range d.Relations {
		id := "sg-" + r.From + "--" + r.To
		want[id] = [2]string{"sg-" + r.From, "sg-" + r.To}
		order = append(order, id)
	}
	for _, o := range oldEdges {
		id, _ := o["id"].(string)
		from, _ := o["fromNode"].(string)
		to, _ := o["toNode"].(string)
		if strings.HasPrefix(id, "sg-") {
			w, ok := want[id]
			if !ok {
				continue
			}
			o["fromNode"], o["toNode"] = w[0], w[1]
			delete(want, id)
		} else if !have[from] || !have[to] { // hand-drawn edge to a deleted card
			continue
		}
		edges = append(edges, o)
	}
	for _, id := range order {
		if w, ok := want[id]; ok {
			edges = append(edges, map[string]any{"id": id, "fromNode": w[0], "fromSide": "right", "toNode": w[1], "toSide": "left"})
			delete(want, id)
		}
	}
	c["nodes"], c["edges"] = nodes, edges
	next, err = encodeCanvas(c)
	return
}

func (d *Store) writeCanvases() error {
	for _, p := range d.Canvases {
		f := filepath.FromSlash(p)
		b, err := os.ReadFile(f)
		missing := errors.Is(err, os.ErrNotExist)
		if err != nil && !missing {
			return err
		}
		now, next, err := d.syncCanvas(b)
		if err != nil {
			return fail("canvas %s: %v", p, err)
		}
		if !missing && bytes.Equal(now, next) { // keep Obsidian's own formatting
			continue
		}
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(f, next, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ---- commands ----

func appendUnique(list []string, v ...string) []string {
	for _, x := range v {
		found := false
		for _, y := range list {
			found = found || x == y
		}
		if !found {
			list = append(list, x)
		}
	}
	return list
}

func without(list []string, v string) (r []string, found bool) {
	for _, x := range list {
		if x == v {
			found = true
		} else {
			r = append(r, x)
		}
	}
	return
}

func cmdTrace(d *Store, a args) error {
	id := a.pos[0]
	if _, err := d.spec(id); err != nil {
		return err
	}
	pats, err := cleanPatterns(a.pos[1])
	if err != nil {
		return err
	}
	for _, p := range appendUnique(d.patternsOf(id), pats...)[len(d.patternsOf(id)):] {
		if strings.HasPrefix(p, "specs/") {
			return fail("specs/ is already checked by specgate; trace implementation files instead")
		}
		d.Traces = append(d.Traces, Trace{id, p})
	}
	return nil
}

func cmdUntrace(d *Store, a args) error {
	reason := strings.TrimSpace(a.o["reason"])
	if reason == "" {
		return fail("--reason is required")
	}
	x := Trace{a.pos[0], a.pos[1]}
	var kept []Trace
	for _, t := range d.Traces {
		if t != x {
			kept = append(kept, t)
		}
	}
	if len(kept) == len(d.Traces) {
		return fail("trace not found: %s -> %s", x.Spec, x.Pattern)
	}
	d.Traces = kept
	d.Unlinked = append(d.Unlinked, Unlinked{x.Spec, x.Pattern, reason, reviewer(a), today()})
	if len(d.patternsOf(x.Spec)) == 0 {
		delete(d.TraceReviews, x.Spec)
		d.unstamp("spec:" + x.Spec)
	}
	return nil
}

func cmdCheckFiles(d *Store, a args) error {
	id := a.pos[0]
	s, err := d.spec(id)
	if err != nil {
		return err
	}
	pats := d.patternsOf(id)
	if len(pats) == 0 {
		return fail("%s has no traced files; run: specgate trace %s <pattern>", id, id)
	}
	if strings.TrimSpace(a.o["reason"]) == "" {
		return fail("--reason is required")
	}
	t, err := workTree(pats)
	if err != nil {
		return err
	}
	now := t.match(pats)
	files := d.changed("spec:"+id, now)
	prev, reviewed := d.TraceReviews[id]
	specChanged := !reviewed || prev.Ver != version(s)
	if !specChanged && len(files) == 0 {
		return fail("%s and its files were already checked", id)
	}
	switch a.o["result"] {
	case "unchanged":
	case "updated":
		if reviewed && !specChanged {
			return fail("%s has not been modified since its files were last checked", id)
		}
		if reviewed && len(files) == 0 {
			return fail("no file of %s has been modified since the last check", id)
		}
	default:
		return fail("--result must be updated or unchanged")
	}
	d.stamp("spec:"+id, now)
	d.TraceReviews[id] = TraceReview{version(s), a.o["result"], strings.TrimSpace(a.o["reason"]), reviewer(a), today()}
	return nil
}

func cmdArtifact(d *Store, a args) error {
	n := a.pos[0]
	if a.has("remove") {
		if _, ok := d.Artifacts[n]; !ok {
			return fail("artifact not found: %s", n)
		}
		delete(d.Artifacts, n)
		d.unstamp("in:" + n)
		d.unstamp("out:" + n)
		return nil
	}
	if !idPattern.MatchString(n) {
		return fail("invalid artifact name %q: use lowercase letters, digits, and hyphens", n)
	}
	out, err := cleanPatterns(a.o["out"])
	if err != nil {
		return fail("--out: %v", err)
	}
	in, err := cleanPatterns(a.o["in"])
	if err != nil {
		return fail("--in: %v", err)
	}
	cmd := strings.TrimSpace(a.o["cmd"])
	if cmd == "" {
		return fail("--cmd is required")
	}
	next := Artifact{strings.Join(out, ","), strings.Join(in, ","), cmd}
	if d.Artifacts[n] != next { // a new recipe must be built before it counts
		d.unstamp("in:" + n)
		d.unstamp("out:" + n)
	}
	d.Artifacts[n] = next
	return nil
}

// cmdBuild is the only place that runs an artifact's command; hooks never execute it.
func cmdBuild(d *Store, n string) error {
	x, ok := d.Artifacts[n]
	if !ok {
		return fail("artifact not found: %s", n)
	}
	in, out := splitCSV(x.Inputs), splitCSV(x.Outputs)
	before, err := workTree(in)
	if err != nil {
		return err
	}
	fmt.Println("Running:", x.Cmd)
	c := exec.Command("sh", "-c", x.Cmd)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fail("artifact %s failed: %v", n, err)
	}
	after, err := workTree(append(append([]string{}, in...), out...))
	if err != nil {
		return err
	}
	// Files that are both input and output may change; other inputs must not move during the build.
	was, is := before.match(in), after.match(in)
	for p := range is {
		if matchesAny(out, p) {
			continue
		}
		if was[p] != is[p] {
			return fail("input %s changed while building %s; run it again", p, n)
		}
	}
	made := after.match(out)
	if len(made) == 0 {
		return fail("artifact %s produced no file matching %s", n, x.Outputs)
	}
	d.stamp("in:"+n, is)
	d.stamp("out:"+n, made)
	return nil
}

func cmdWhy(d *Store, a args) error {
	p, err := cleanPattern(a.pos[0])
	if err != nil {
		return err
	}
	type owner struct {
		Spec    string   `json:"spec"`
		Title   string   `json:"title"`
		Affects []string `json:"affects"`
	}
	out := struct {
		Path      string   `json:"path"`
		Specs     []owner  `json:"specs"`
		InputOf   []string `json:"input_of"`
		Generated []string `json:"generated_by"`
	}{path.Clean(p), []owner{}, []string{}, []string{}}
	for _, id := range d.ids() {
		if !matchesAny(d.patternsOf(id), out.Path) {
			continue
		}
		o := owner{id, d.Specs[id].Title, []string{}}
		for _, r := range d.Relations {
			if r.From == id {
				o.Affects = append(o.Affects, r.To)
			}
		}
		out.Specs = append(out.Specs, o)
	}
	for _, n := range d.artifactNames() {
		if matchesAny(splitCSV(d.Artifacts[n].Inputs), out.Path) {
			out.InputOf = append(out.InputOf, n)
		}
		if matchesAny(splitCSV(d.Artifacts[n].Outputs), out.Path) {
			out.Generated = append(out.Generated, n)
		}
	}
	if a.has("json") {
		return printJSON(out)
	}
	if len(out.Specs)+len(out.InputOf)+len(out.Generated) == 0 {
		fmt.Println("No spec covers", out.Path)
	}
	for _, o := range out.Specs {
		fmt.Printf("%s  %s\n", o.Spec, o.Title)
		if len(o.Affects) > 0 {
			fmt.Println("  if the spec changes, also check:", strings.Join(o.Affects, ", "))
		}
	}
	for _, n := range out.InputOf {
		fmt.Printf("input of artifact %s (run after editing: specgate build %s)\n", n, n)
	}
	for _, n := range out.Generated {
		fmt.Printf("generated by artifact %s; edit its inputs instead\n", n)
	}
	return nil
}

func cmdCoverage(d *Store, a args) error {
	t, err := workTree(d.allPatterns())
	if err != nil {
		return err
	}
	type row struct {
		Spec  string `json:"spec"`
		Files int    `json:"files"`
	}
	out := struct {
		Specs    []row    `json:"specs"`
		Covered  int      `json:"covered_files"`
		Orphaned []string `json:"files_without_spec"`
		Warning  string   `json:"warning,omitempty"`
	}{Specs: []row{}, Orphaned: []string{}}
	if len(d.Specs) > 0 && len(d.Covers) == 0 {
		out.Warning = "no cover pattern is set; run: specgate cover <pattern>"
	}
	var pats []string
	for _, id := range d.ids() {
		out.Specs = append(out.Specs, row{id, len(t.match(d.patternsOf(id)))})
		pats = append(pats, d.patternsOf(id)...)
	}
	for _, x := range d.Artifacts {
		pats = append(pats, splitCSV(x.Outputs)...)
	}
	for _, p := range t.paths {
		if !matchesAny(d.Covers, p) {
			continue
		}
		if matchesAny(pats, p) {
			out.Covered++
		} else {
			out.Orphaned = append(out.Orphaned, p)
		}
	}
	if a.has("json") {
		return printJSON(out)
	}
	for _, r := range out.Specs {
		note := ""
		if len(d.patternsOf(r.Spec)) == 0 {
			note = "  (no files traced)"
		} else if r.Files == 0 {
			note = "  (planned: no matching file yet)"
		}
		fmt.Printf("%4d  %s%s\n", r.Files, r.Spec, note)
	}
	fmt.Printf("\n%d covered file(s), %d without a spec\n", out.Covered, len(out.Orphaned))
	if out.Warning != "" {
		fmt.Printf("Warning: %s\n", out.Warning)
	}
	for _, p := range out.Orphaned {
		fmt.Println("  " + p)
	}
	return nil
}

// mergeTraces merges file links from both branches. Anything not checked together on one branch must be checked again.
func mergeTraces(d, base, ours, theirs *Store) error {
	set := func(l []string) map[string]bool {
		m := map[string]bool{}
		for _, x := range l {
			m[x] = true
		}
		return m
	}
	keys := func(m map[string]bool) (r []string) {
		for k := range m {
			r = append(r, k)
		}
		return
	}
	traces := func(s *Store) map[Trace]bool {
		m := map[Trace]bool{}
		for _, t := range s.Traces {
			m[t] = true
		}
		return m
	}
	tr, _ := mergeThree(traces(base), traces(ours), traces(theirs))
	for t := range tr {
		if _, ok := d.Specs[t.Spec]; !ok {
			return fail("files %s require spec %s, which was deleted on another branch", t.Pattern, t.Spec)
		}
		d.Traces = append(d.Traces, t)
	}
	c, _ := mergeThree(set(base.Covers), set(ours.Covers), set(theirs.Covers))
	d.Covers = keys(c)
	v, _ := mergeThree(set(base.Canvases), set(ours.Canvases), set(theirs.Canvases))
	d.Canvases = keys(v)

	var clash []string
	d.Artifacts, clash = mergeThree(base.Artifacts, ours.Artifacts, theirs.Artifacts)
	if len(clash) > 0 {
		sort.Strings(clash)
		return fail("artifact changed on both branches: %s; make them equal on one branch first", strings.Join(clash, ", "))
	}
	var lost [][2]string
	d.Stamps, lost = mergeThree(base.Stamps, ours.Stamps, theirs.Stamps)
	for _, k := range lost {
		delete(d.Stamps, k)
	}
	var unsure []string
	d.TraceReviews, unsure = mergeThree(base.TraceReviews, ours.TraceReviews, theirs.TraceReviews)
	for _, k := range unsure {
		delete(d.TraceReviews, k)
	}
	same := func(id string, x *Store) bool {
		if x.Specs[id] != d.Specs[id] {
			return false
		}
		n := 0
		for k, b := range d.Stamps {
			if k[0] == "spec:"+id {
				if x.Stamps[k] != b {
					return false
				}
				n++
			}
		}
		for k := range x.Stamps {
			if k[0] == "spec:"+id {
				n--
			}
		}
		return n == 0
	}
	for id := range d.TraceReviews {
		if !same(id, ours) && !same(id, theirs) {
			delete(d.TraceReviews, id)
		}
	}
	return nil
}
