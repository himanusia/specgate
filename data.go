package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

const dbFile = "specs/spec.db"

type Spec struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Owner string `json:"owner"`
}

type Relation struct{ From, To string }

type Review struct {
	VerA, VerB, Result, Reason, By, Date string
}

type Unlinked struct {
	From, To, Reason, By, Date string
}

type Store struct {
	Specs     map[string]Spec
	Relations []Relation
	Reviews   map[[2]string]Review
	Unlinked  []Unlinked

	Traces       []Trace
	TraceReviews map[string]TraceReview
	Artifacts    map[string]Artifact
	Stamps       Stamps
	Covers       []string
	Canvases     []string
	Facts        map[string]Fact
}

func emptyStore() *Store {
	return &Store{Specs: map[string]Spec{}, Reviews: map[[2]string]Review{}, TraceReviews: map[string]TraceReview{}, Artifacts: map[string]Artifact{}, Stamps: Stamps{}, Facts: map[string]Fact{}}
}

const schema = `
CREATE TABLE spec (
  id TEXT PRIMARY KEY,
  grp TEXT NOT NULL CHECK (grp IN ('functional','interface','data','quality','constraint')),
  title TEXT NOT NULL,
  body TEXT NOT NULL CHECK (body <> ''),
  owner TEXT NOT NULL
) STRICT;
CREATE TABLE relation (
  src TEXT NOT NULL REFERENCES spec(id),
  dst TEXT NOT NULL REFERENCES spec(id),
  PRIMARY KEY (src, dst),
  CHECK (src <> dst)
) STRICT;
CREATE TABLE review (
  a TEXT NOT NULL REFERENCES spec(id),
  b TEXT NOT NULL REFERENCES spec(id),
  ver_a TEXT NOT NULL,
  ver_b TEXT NOT NULL,
  result TEXT NOT NULL CHECK (result IN ('initial','updated','unchanged')),
  reason TEXT NOT NULL CHECK (reason <> ''),
  reviewer TEXT NOT NULL,
  reviewed_at TEXT NOT NULL,
  PRIMARY KEY (a, b),
  CHECK (a < b)
) STRICT;
CREATE TABLE unlinked (
  src TEXT NOT NULL,
  dst TEXT NOT NULL,
  reason TEXT NOT NULL CHECK (reason <> ''),
  reviewer TEXT NOT NULL,
  unlinked_at TEXT NOT NULL
) STRICT;
PRAGMA user_version = 1;`

// normalize sorts relations and drops reviews whose relations no longer exist.
func (d *Store) normalize() {
	sort.Slice(d.Relations, func(i, j int) bool {
		a, b := d.Relations[i], d.Relations[j]
		return a.From < b.From || a.From == b.From && a.To < b.To
	})
	present := map[[2]string]bool{}
	for _, r := range d.Relations {
		present[orderPair(r.From, r.To)] = true
	}
	for k := range d.Reviews {
		if !present[k] {
			delete(d.Reviews, k)
		}
	}
	sort.Slice(d.Traces, func(i, j int) bool {
		a, b := d.Traces[i], d.Traces[j]
		return a.Spec < b.Spec || a.Spec == b.Spec && a.Pattern < b.Pattern
	})
	sort.Strings(d.Covers)
	sort.Strings(d.Canvases)
}

func openDB(p, mode string) (*sql.DB, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=" + mode + "&_pragma=foreign_keys(1)"}
	db, err := sql.Open("sqlite", u.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func loadDB(p string) (*Store, error) {
	db, err := openDB(p, "ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return nil, fail("cannot read spec.db: %v", err)
	}
	if v != 1 && v != 2 && v != 3 {
		return nil, fail("unsupported spec.db version: %d", v)
	}
	d := emptyStore()
	read := func(q string, f func(*sql.Rows) error) {
		if err != nil {
			return
		}
		var r *sql.Rows
		if r, err = db.Query(q); err != nil {
			return
		}
		defer r.Close()
		for r.Next() {
			if err = f(r); err != nil {
				return
			}
		}
		err = r.Err()
	}
	read("SELECT id, grp, title, body, owner FROM spec", func(r *sql.Rows) error {
		var s Spec
		e := r.Scan(&s.ID, &s.Group, &s.Title, &s.Body, &s.Owner)
		d.Specs[s.ID] = s
		return e
	})
	read("SELECT src, dst FROM relation ORDER BY src, dst", func(r *sql.Rows) error {
		var x Relation
		e := r.Scan(&x.From, &x.To)
		d.Relations = append(d.Relations, x)
		return e
	})
	read("SELECT a, b, ver_a, ver_b, result, reason, reviewer, reviewed_at FROM review", func(r *sql.Rows) error {
		var k [2]string
		var c Review
		e := r.Scan(&k[0], &k[1], &c.VerA, &c.VerB, &c.Result, &c.Reason, &c.By, &c.Date)
		d.Reviews[k] = c
		return e
	})
	read("SELECT src, dst, reason, reviewer, unlinked_at FROM unlinked ORDER BY rowid", func(r *sql.Rows) error {
		var l Unlinked
		e := r.Scan(&l.From, &l.To, &l.Reason, &l.By, &l.Date)
		d.Unlinked = append(d.Unlinked, l)
		return e
	})
	if v >= 2 {
		read("SELECT spec, pattern FROM trace ORDER BY spec, pattern", func(r *sql.Rows) error {
			var t Trace
			e := r.Scan(&t.Spec, &t.Pattern)
			d.Traces = append(d.Traces, t)
			return e
		})
		read("SELECT spec, ver, result, reason, reviewer, reviewed_at FROM trace_review", func(r *sql.Rows) error {
			var id string
			var c TraceReview
			e := r.Scan(&id, &c.Ver, &c.Result, &c.Reason, &c.By, &c.Date)
			d.TraceReviews[id] = c
			return e
		})
		read("SELECT name, outputs, inputs, cmd FROM artifact", func(r *sql.Rows) error {
			var n string
			var a Artifact
			e := r.Scan(&n, &a.Outputs, &a.Inputs, &a.Cmd)
			d.Artifacts[n] = a
			return e
		})
		read("SELECT owner, path, blob FROM stamp", func(r *sql.Rows) error {
			var k [2]string
			var b string
			e := r.Scan(&k[0], &k[1], &b)
			d.Stamps[k] = b
			return e
		})
		read("SELECT pattern FROM cover ORDER BY pattern", func(r *sql.Rows) error {
			var x string
			e := r.Scan(&x)
			d.Covers = append(d.Covers, x)
			return e
		})
		read("SELECT path FROM canvas ORDER BY path", func(r *sql.Rows) error {
			var x string
			e := r.Scan(&x)
			d.Canvases = append(d.Canvases, x)
			return e
		})
	}
	if v >= 3 {
		read("SELECT name, spec, source, match_re, scale, says, in_pats, except_pats FROM fact ORDER BY name", func(r *sql.Rows) error {
			var name string
			var row factRow
			if e := r.Scan(&name, &row.Spec, &row.Source, &row.Match, &row.Scale, &row.Says, &row.In, &row.Except); e != nil {
				return e
			}
			f, e := rowToFact(name, row)
			if e != nil {
				return e
			}
			d.Facts[name] = f
			return nil
		})
	}
	if err != nil {
		return nil, fail("cannot read spec.db: %v", err)
	}
	return d, nil
}

// writeStore rebuilds spec.db from scratch in deterministic order so identical content yields identical bytes.
func writeStore(d *Store) error {
	d.normalize()
	tmp := dbFile + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer os.Remove(tmp)
	db, err := openDB(tmp, "rwc")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	if d.usesTraces() || d.usesFacts() { // stay readable by older versions until file links or facts are used
		if _, err := db.Exec(traceSchema); err != nil {
			return err
		}
	}
	if d.usesFacts() {
		if _, err := db.Exec(factSchema); err != nil {
			return err
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	execStmt := func(q string, a ...any) {
		if err == nil {
			_, err = tx.Exec(q, a...)
		}
	}
	for _, id := range d.ids() {
		s := d.Specs[id]
		execStmt("INSERT INTO spec VALUES (?,?,?,?,?)", s.ID, s.Group, s.Title, s.Body, s.Owner)
	}
	for _, r := range d.Relations {
		execStmt("INSERT INTO relation VALUES (?,?)", r.From, r.To)
	}
	keys, _ := d.pairs()
	for _, k := range keys {
		if c, ok := d.Reviews[k]; ok {
			execStmt("INSERT INTO review VALUES (?,?,?,?,?,?,?,?)", k[0], k[1], c.VerA, c.VerB, c.Result, c.Reason, c.By, c.Date)
		}
	}
	for _, l := range d.Unlinked {
		execStmt("INSERT INTO unlinked VALUES (?,?,?,?,?)", l.From, l.To, l.Reason, l.By, l.Date)
	}
	if d.usesTraces() || d.usesFacts() {
		for _, t := range d.Traces {
			execStmt("INSERT INTO trace VALUES (?,?)", t.Spec, t.Pattern)
		}
		for _, id := range d.ids() {
			if c, ok := d.TraceReviews[id]; ok {
				execStmt("INSERT INTO trace_review VALUES (?,?,?,?,?,?)", id, c.Ver, c.Result, c.Reason, c.By, c.Date)
			}
		}
		for _, n := range d.artifactNames() {
			a := d.Artifacts[n]
			execStmt("INSERT INTO artifact VALUES (?,?,?,?)", n, a.Outputs, a.Inputs, a.Cmd)
		}
		var stamps [][2]string
		for k := range d.Stamps {
			stamps = append(stamps, k)
		}
		sort.Slice(stamps, func(i, j int) bool {
			a, b := stamps[i], stamps[j]
			return a[0] < b[0] || a[0] == b[0] && a[1] < b[1]
		})
		for _, k := range stamps {
			execStmt("INSERT INTO stamp VALUES (?,?,?)", k[0], k[1], d.Stamps[k])
		}
		for _, x := range d.Covers {
			execStmt("INSERT INTO cover VALUES (?)", x)
		}
		for _, x := range d.Canvases {
			execStmt("INSERT INTO canvas VALUES (?)", x)
		}
	}
	if d.usesFacts() {
		for _, n := range d.factNames() {
			r := factToRow(d.Facts[n])
			execStmt("INSERT INTO fact VALUES (?,?,?,?,?,?,?,?)", n, r.Spec, r.Source, r.Match, r.Scale, r.Says, r.In, r.Except)
		}
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dbFile); err != nil {
		return err
	}
	md := d.markdown()
	existing, err := workMarkdown()
	if err != nil {
		return err
	}
	for n := range existing {
		if _, ok := md[n]; !ok {
			if err := os.Remove(filepath.Join("specs", filepath.FromSlash(n))); err != nil {
				return err
			}
		}
	}
	for n, t := range md {
		if existing[n] != t {
			if err := os.WriteFile(filepath.Join("specs", filepath.FromSlash(n)), []byte(t), 0o644); err != nil {
				return err
			}
		}
	}
	return d.writeCanvases()
}

// mergeThree performs a 3-way map merge. Keys changed differently on both sides are returned as conflicts.
func mergeThree[K comparable, V comparable](base, ours, theirs map[K]V) (out map[K]V, conflicts []K) {
	out = map[K]V{}
	all := map[K]bool{}
	for _, m := range []map[K]V{base, ours, theirs} {
		for k := range m {
			all[k] = true
		}
	}
	for k := range all {
		d, dk := base[k]
		a, ak := ours[k]
		b, bk := theirs[k]
		v, ok := a, ak
		switch {
		case ak == bk && a == b:
		case ak == dk && a == d:
			v, ok = b, bk
		case bk == dk && b == d:
		default:
			conflicts = append(conflicts, k)
		}
		if ok {
			out[k] = v
		}
	}
	return
}

func cmdMerge(pick string) error {
	u, err := git("ls-files", "-u", "--", dbFile)
	if err != nil {
		return err
	}
	if u == "" {
		return fail("no merge conflict on specs/spec.db")
	}
	var v [3]*Store
	for i := range v {
		if v[i], err = gitStore(fmt.Sprintf(":%d", i+1)); err != nil {
			return err
		}
		if v[i] == nil {
			if i > 0 {
				return fail("spec.db was deleted on one branch; resolve manually")
			}
			v[i] = emptyStore()
		}
	}
	base, ours, theirs := v[0], v[1], v[2]
	choices := map[string]string{}
	for _, x := range splitCSV(pick) {
		id, side, _ := strings.Cut(x, "=")
		if side != "ours" && side != "theirs" {
			return fail("--pick must use id=ours or id=theirs")
		}
		choices[id] = side
	}
	d := emptyStore()
	var conflicts []string
	d.Specs, conflicts = mergeThree(base.Specs, ours.Specs, theirs.Specs)
	sort.Strings(conflicts)
	var unresolved []string
	for _, id := range conflicts {
		src := ours
		switch choices[id] {
		case "theirs":
			src = theirs
		case "ours":
		default:
			unresolved = append(unresolved, id)
			continue
		}
		delete(d.Specs, id)
		if s, ok := src.Specs[id]; ok {
			d.Specs[id] = s
		}
	}
	if len(unresolved) > 0 {
		show := func(m map[string]Spec, id string) string {
			if s, ok := m[id]; ok {
				return s.Body
			}
			return "(deleted)"
		}
		for _, id := range unresolved {
			fmt.Printf("== %s ==\nours:\n%s\n\ntheirs:\n%s\n\n", id, show(ours.Specs, id), show(theirs.Specs, id))
		}
		return fail("modified on both branches: %s\nPick with: specgate merge --pick %s=ours", strings.Join(unresolved, ", "), strings.Join(unresolved, "=ours,"))
	}
	relSet := func(x *Store) map[Relation]bool {
		m := map[Relation]bool{}
		for _, r := range x.Relations {
			m[r] = true
		}
		return m
	}
	rel, _ := mergeThree(relSet(base), relSet(ours), relSet(theirs))
	for r := range rel {
		for _, id := range []string{r.From, r.To} {
			if _, ok := d.Specs[id]; !ok {
				return fail("relation %s -> %s requires %s, which was deleted on another branch", r.From, r.To, id)
			}
		}
		d.Relations = append(d.Relations, r)
	}
	var uncertain [][2]string
	d.Reviews, uncertain = mergeThree(base.Reviews, ours.Reviews, theirs.Reviews)
	for _, k := range uncertain {
		delete(d.Reviews, k)
	}
	// If the two endpoints came from different branches, this pair was never reviewed together.
	for k := range d.Reviews {
		a, b := d.Specs[k[0]], d.Specs[k[1]]
		if !(ours.Specs[k[0]] == a && ours.Specs[k[1]] == b) && !(theirs.Specs[k[0]] == a && theirs.Specs[k[1]] == b) {
			delete(d.Reviews, k)
		}
	}
	seen := map[Unlinked]bool{}
	for _, l := range append(append([]Unlinked{}, ours.Unlinked...), theirs.Unlinked...) {
		if !seen[l] {
			seen[l] = true
			d.Unlinked = append(d.Unlinked, l)
		}
	}
	if err := mergeTraces(d, base, ours, theirs); err != nil {
		return err
	}
	if err := mergeFacts(d, base, ours, theirs); err != nil {
		return err
	}
	if err := writeStore(d); err != nil {
		return err
	}
	if _, err := git(append([]string{"add", "-A", "--", "specs"}, d.Canvases...)...); err != nil {
		return err
	}
	fmt.Println("specs/ merged.")
	open, err := printPending(d)
	if err != nil {
		return err
	}
	if open {
		fmt.Println("After checking all pending relations, run: git add specs && git commit")
	}
	return nil
}
