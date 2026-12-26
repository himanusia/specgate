package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Fact owns a single value extracted from Source and tracks copies matching Says elsewhere in the repo.
type Fact struct {
	Name   string   `json:"name"`
	Spec   string   `json:"spec"`
	Source string   `json:"source"`
	Match  string   `json:"match"`
	Scale  string   `json:"scale,omitempty"`
	Says   []string `json:"says"`
	In     []string `json:"in,omitempty"`
	Except []string `json:"except,omitempty"`
}

// factRow is the comparable SQLite representation used for deterministic writes and 3-way merges.
type factRow struct {
	Spec, Source, Match, Scale, Says, In, Except string
}

const factSchema = `
CREATE TABLE fact (
  name TEXT PRIMARY KEY,
  spec TEXT NOT NULL REFERENCES spec(id),
  source TEXT NOT NULL CHECK (source <> ''),
  match_re TEXT NOT NULL CHECK (match_re <> ''),
  scale TEXT NOT NULL,
  says TEXT NOT NULL CHECK (says <> ''),
  in_pats TEXT NOT NULL,
  except_pats TEXT NOT NULL
) STRICT;
PRAGMA user_version = 3;`

func (d *Store) usesFacts() bool {
	return len(d.Facts) > 0
}

func (d *Store) factNames() (r []string) {
	for n := range d.Facts {
		r = append(r, n)
	}
	sort.Strings(r)
	return
}

func (d *Store) factsOf(specID string) (r []string) {
	for _, n := range d.factNames() {
		if d.Facts[n].Spec == specID {
			r = append(r, n)
		}
	}
	return
}

func marshalStringSlice(xs []string) string {
	if xs == nil {
		xs = []string{}
	}
	b, _ := json.Marshal(xs)
	return string(b)
}

func unmarshalStringSlice(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func factToRow(f Fact) factRow {
	return factRow{
		Spec:   f.Spec,
		Source: f.Source,
		Match:  f.Match,
		Scale:  f.Scale,
		Says:   marshalStringSlice(f.Says),
		In:     marshalStringSlice(f.In),
		Except: marshalStringSlice(f.Except),
	}
}

func rowToFact(name string, r factRow) (Fact, error) {
	says, err := unmarshalStringSlice(r.Says)
	if err != nil {
		return Fact{}, err
	}
	in, err := unmarshalStringSlice(r.In)
	if err != nil {
		return Fact{}, err
	}
	except, err := unmarshalStringSlice(r.Except)
	if err != nil {
		return Fact{}, err
	}
	return Fact{
		Name:   name,
		Spec:   r.Spec,
		Source: r.Source,
		Match:  r.Match,
		Scale:  r.Scale,
		Says:   says,
		In:     in,
		Except: except,
	}, nil
}

// trackedTree returns all Git-tracked regular files, reading from the index when staged is true
// or from the working tree otherwise.
func trackedTree(staged bool) (Tree, error) {
	t, err := indexTree()
	if err != nil {
		return t, err
	}
	sort.Strings(t.paths)
	if !staged {
		t.read = func(p string) ([]byte, error) { return os.ReadFile(filepath.FromSlash(p)) }
	}
	return t, nil
}

var numLiteralPattern = regexp.MustCompile(`^-?\d+(?:\.\d+)?$`)

func readFactValue(t Tree, f Fact) (string, error) {
	b, err := t.read(f.Source)
	if err != nil {
		return "", fail("fact %s: missing source %s", f.Name, f.Source)
	}
	re, err := regexp.Compile(f.Match)
	if err != nil {
		return "", fail("fact %s: invalid --match regex: %v", f.Name, err)
	}
	if re.NumSubexp() != 1 {
		return "", fail("fact %s: --match regex must have exactly one capture group", f.Name)
	}
	matches := re.FindAllSubmatch(b, -1)
	if len(matches) == 0 {
		return "", fail("fact %s: no match in %s", f.Name, f.Source)
	}
	if len(matches) > 1 {
		return "", fail("fact %s: more than one match in %s", f.Name, f.Source)
	}
	raw := string(matches[0][1])
	if f.Scale == "" {
		return raw, nil
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return "", fail("fact %s: source value %q is not numeric for --scale %s", f.Name, raw, f.Scale)
	}
	scale, err := strconv.ParseFloat(f.Scale, 64)
	if err != nil {
		return "", fail("fact %s: invalid --scale %q: %v", f.Name, f.Scale, err)
	}
	return strconv.FormatFloat(val*scale, 'f', -1, 64), nil
}

func compileSays(says, expected string) (*regexp.Regexp, error) {
	if strings.Count(says, "{}") != 1 {
		return nil, fail("--says %q must contain {} exactly once", says)
	}
	prefix, suffix, _ := strings.Cut(says, "{}")
	var valuePat string
	switch {
	case numLiteralPattern.MatchString(expected):
		valuePat = `(-?\d+(?:\.\d+)?)`
	case prefix != "" && suffix != "":
		valuePat = `([^\r\n]+?)`
	default:
		valuePat = `([^\s"'` + "`" + `,;()\[\]{}]+)`
	}
	return regexp.Compile(regexp.QuoteMeta(prefix) + valuePat + regexp.QuoteMeta(suffix))
}

type factHit struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Found    string `json:"says"`
	Expected string `json:"-"`
	Start    int    `json:"-"`
	End      int    `json:"-"`
	Stale    bool   `json:"stale"`
}

func scanFact(t Tree, f Fact) (string, []factHit, error) {
	expected, err := readFactValue(t, f)
	if err != nil {
		return "", nil, err
	}
	var regexps []*regexp.Regexp
	for _, s := range f.Says {
		re, err := compileSays(s, expected)
		if err != nil {
			return expected, nil, fail("fact %s: %v", f.Name, err)
		}
		regexps = append(regexps, re)
	}
	var hits []factHit
	for _, p := range t.paths {
		if p == f.Source {
			continue
		}
		if len(f.In) > 0 && !matchesAny(f.In, p) {
			continue
		}
		if len(f.Except) > 0 && matchesAny(f.Except, p) {
			continue
		}
		b, err := t.read(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return expected, nil, err
		}
		if bytes.IndexByte(b, 0) >= 0 {
			continue
		}
		for _, re := range regexps {
			for _, loc := range re.FindAllSubmatchIndex(b, -1) {
				found := string(b[loc[2]:loc[3]])
				line := 1 + bytes.Count(b[:loc[0]], []byte("\n"))
				hits = append(hits, factHit{
					Path:     p,
					Line:     line,
					Found:    found,
					Expected: expected,
					Start:    loc[2],
					End:      loc[3],
					Stale:    found != expected,
				})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Path != hits[j].Path {
			return hits[i].Path < hits[j].Path
		}
		return hits[i].Start < hits[j].Start
	})
	// Two --says forms can match the same text. Keep one, or --fix would edit it twice.
	uniq := hits[:0]
	for _, h := range hits {
		if n := len(uniq); n > 0 && uniq[n-1].Path == h.Path && h.Start < uniq[n-1].End {
			continue
		}
		uniq = append(uniq, h)
	}
	return expected, uniq, nil
}

func (d *Store) factProblems(t Tree) (m []string) {
	for _, n := range d.factNames() {
		f := d.Facts[n]
		_, hits, err := scanFact(t, f)
		if err != nil {
			m = append(m, err.Error())
			continue
		}
		for _, h := range hits {
			if h.Stale {
				m = append(m, fmt.Sprintf("%s:%d: says %s, source says %s", h.Path, h.Line, h.Found, h.Expected))
			}
		}
	}
	return
}

func cmdFactFix(d *Store, name string) error {
	f, ok := d.Facts[name]
	if !ok {
		return fail("fact not found: %s", name)
	}
	t, err := trackedTree(false)
	if err != nil {
		return err
	}
	expected, hits, err := scanFact(t, f)
	if err != nil {
		return err
	}
	byFile := map[string][]factHit{}
	var files []string
	for _, h := range hits {
		if !h.Stale {
			continue
		}
		if _, seen := byFile[h.Path]; !seen {
			files = append(files, h.Path)
		}
		byFile[h.Path] = append(byFile[h.Path], h)
	}
	sort.Strings(files)
	if len(files) == 0 {
		fmt.Printf("No stale copies of %s (source says %s).\n", name, expected)
		return nil
	}
	for _, p := range files {
		b, err := os.ReadFile(filepath.FromSlash(p))
		if err != nil {
			return err
		}
		fhits := byFile[p]
		// Print in forward order, apply edits from end to start so byte offsets stay valid.
		for _, h := range fhits {
			fmt.Printf("%s:%d: %s -> %s\n", h.Path, h.Line, h.Found, h.Expected)
		}
		out := append([]byte(nil), b...)
		for i := len(fhits) - 1; i >= 0; i-- {
			h := fhits[i]
			next := make([]byte, 0, len(out)-(h.End-h.Start)+len(h.Expected))
			next = append(next, out[:h.Start]...)
			next = append(next, h.Expected...)
			next = append(next, out[h.End:]...)
			out = next
		}
		if err := os.WriteFile(filepath.FromSlash(p), out, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func cmdFact(d *Store, a args) error {
	if a.has("remove") {
		if len(a.pos) != 1 {
			return fail("fact --remove expects 1 argument (<name>)")
		}
		name := a.pos[0]
		f, ok := d.Facts[name]
		if !ok {
			return fail("fact not found: %s", name)
		}
		reason := strings.TrimSpace(a.o["reason"])
		if reason == "" {
			return fail("--reason is required")
		}
		delete(d.Facts, name)
		d.Unlinked = append(d.Unlinked, Unlinked{"fact:" + name, f.Spec, reason, reviewer(a), today()})
		return nil
	}
	if len(a.pos) != 2 {
		return fail("fact expects 2 arguments (<spec> <name>)")
	}
	specID, name := a.pos[0], a.pos[1]
	if _, err := d.spec(specID); err != nil {
		return err
	}
	if !idPattern.MatchString(name) {
		return fail("invalid fact name %q: use lowercase letters, digits, and hyphens", name)
	}
	src, err := cleanPattern(a.o["source"])
	if err != nil {
		return fail("--source: %v", err)
	}
	matchStr := a.o["match"]
	if matchStr == "" {
		return fail("--match is required")
	}
	re, err := regexp.Compile(matchStr)
	if err != nil {
		return fail("--match: %v", err)
	}
	if re.NumSubexp() != 1 {
		return fail("--match regex must have exactly one capture group")
	}
	scale := strings.TrimSpace(a.o["scale"])
	if scale != "" {
		if _, err := strconv.ParseFloat(scale, 64); err != nil {
			return fail("--scale must be a number: %v", err)
		}
	}
	saysList := a.multi["says"]
	if len(saysList) == 0 {
		return fail("at least one --says is required")
	}
	for _, s := range saysList {
		if strings.Count(s, "{}") != 1 {
			return fail("--says %q must contain {} exactly once", s)
		}
	}
	var inPats, exceptPats []string
	for _, raw := range a.multi["in"] {
		p, err := cleanPattern(raw)
		if err != nil {
			return fail("--in: %v", err)
		}
		inPats = appendUnique(inPats, p)
	}
	for _, raw := range a.multi["except"] {
		p, err := cleanPattern(raw)
		if err != nil {
			return fail("--except: %v", err)
		}
		exceptPats = appendUnique(exceptPats, p)
	}
	d.Facts[name] = Fact{
		Name:   name,
		Spec:   specID,
		Source: src,
		Match:  matchStr,
		Scale:  scale,
		Says:   saysList,
		In:     inPats,
		Except: exceptPats,
	}
	return nil
}

func cmdFacts(d *Store, a args) error {
	t, err := trackedTree(false)
	if err != nil {
		return err
	}
	type item struct {
		Name    string    `json:"name"`
		Spec    string    `json:"spec"`
		Source  string    `json:"source"`
		Value   string    `json:"value,omitempty"`
		Matches []factHit `json:"matches"`
		Error   string    `json:"error,omitempty"`
	}
	items := []item{}
	for _, n := range d.factNames() {
		f := d.Facts[n]
		val, hits, err := scanFact(t, f)
		if hits == nil {
			hits = []factHit{}
		}
		it := item{Name: f.Name, Spec: f.Spec, Source: f.Source, Value: val, Matches: hits}
		if err != nil {
			it.Error = err.Error()
		}
		items = append(items, it)
	}
	if a.has("json") {
		return printJSON(items)
	}
	if len(items) == 0 {
		fmt.Println("No facts defined.")
		return nil
	}
	for _, it := range items {
		if it.Error != "" {
			fmt.Printf("%s  ERROR: %s\n", it.Name, it.Error)
			continue
		}
		fmt.Printf("%s = %s (source: %s, spec: %s)\n", it.Name, it.Value, it.Source, it.Spec)
		for _, h := range it.Matches {
			note := ""
			if h.Stale {
				note = "  (stale)"
			}
			fmt.Printf("  %s:%d: %s%s\n", h.Path, h.Line, h.Found, note)
		}
	}
	return nil
}

func mergeFacts(d, base, ours, theirs *Store) error {
	rows := func(s *Store) map[string]factRow {
		m := map[string]factRow{}
		for n, f := range s.Facts {
			m[n] = factToRow(f)
		}
		return m
	}
	merged, clash := mergeThree(rows(base), rows(ours), rows(theirs))
	if len(clash) > 0 {
		sort.Strings(clash)
		return fail("fact changed on both branches: %s; make them equal on one branch first", strings.Join(clash, ", "))
	}
	for n, r := range merged {
		if _, ok := d.Specs[r.Spec]; !ok {
			return fail("fact %s requires spec %s, which was deleted on another branch", n, r.Spec)
		}
		f, err := rowToFact(n, r)
		if err != nil {
			return err
		}
		d.Facts[n] = f
	}
	return nil
}
