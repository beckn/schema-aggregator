// adapterload loads every published <Class>/<version>/attributes.yaml the way
// the ONIX adapter's extended-schema validation does (beckn-onix
// pkg/plugin/implementation/schemav2validator/extended_schema.go: kin-openapi
// LoadFromURI with external refs; the version below is the one beckn-onix
// pins) and compares the result with a baseline of known failures.
//
//	LOAD-FAIL  the adapter cannot load the file, so every message that uses
//	           it is rejected (SCH_SCHEMA_ADAPTATION_FAILED)
//	STRIP      a component requires @context or @type at its top level,
//	           through allOf, or in a oneOf/anyOf branch reached through
//	           allOf; adapters up to v1.9.5 remove both keys before
//	           validating, so such an object can never pass there
//
// https://schema.nfh.global/... is served from the site root being checked
// (the tree about to be published); a URL that maps to a folder or a missing
// file fails, as the live site's HTML index page or 404 would. Other hosts are
// fetched over HTTP.
//
// Usage: adapterload <siteRoot> <baseline.tsv>
// Exit 1 when a LOAD-FAIL is not in the baseline. STRIP lines are reported,
// never fatal. A markdown summary goes to $GITHUB_STEP_SUMMARY when set, and
// to the file named by $ADAPTERLOAD_REPORT when set.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
)

var (
	site   string
	client = &http.Client{Timeout: 30 * time.Second}
	mu     sync.Mutex
	remote = map[string][]byte{}
	rerr   = map[string]error{}
)

func read(_ *openapi3.Loader, u *url.URL) ([]byte, error) {
	s := strings.SplitN(u.String(), "#", 2)[0]
	if u.Host == "schema.nfh.global" {
		p := filepath.Join(site, strings.TrimPrefix(u.Path, "/"))
		st, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("404 on the site: %s", s)
		}
		if st.IsDir() {
			return nil, fmt.Errorf("ref to a folder (the site serves an HTML index there): %s", s)
		}
		return os.ReadFile(p)
	}
	mu.Lock()
	if b, ok := remote[s]; ok {
		mu.Unlock()
		return b, nil
	}
	if e, ok := rerr[s]; ok {
		mu.Unlock()
		return nil, e
	}
	mu.Unlock()
	var b []byte
	resp, err := client.Get(s)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err = fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, s)
		} else {
			b, err = io.ReadAll(resp.Body)
		}
	}
	mu.Lock()
	if err != nil {
		rerr[s] = err
	} else {
		remote[s] = b
	}
	mu.Unlock()
	return b, err
}

func topRequired(s *openapi3.Schema, seen map[*openapi3.Schema]bool) map[string]bool {
	out := map[string]bool{}
	if s == nil || seen[s] {
		return out
	}
	seen[s] = true
	for _, r := range s.Required {
		out[r] = true
	}
	for _, a := range s.AllOf {
		if a != nil {
			for r := range topRequired(a.Value, seen) {
				out[r] = true
			}
		}
	}
	return out
}

func choiceBranches(s *openapi3.Schema) openapi3.SchemaRefs {
	var out openapi3.SchemaRefs
	seen := map[*openapi3.Schema]bool{}
	var walk func(*openapi3.Schema)
	walk = func(x *openapi3.Schema) {
		if x == nil || seen[x] {
			return
		}
		seen[x] = true
		out = append(out, x.OneOf...)
		out = append(out, x.AnyOf...)
		for _, a := range x.AllOf {
			if a != nil {
				walk(a.Value)
			}
		}
	}
	walk(s)
	return out
}

func strippedKeys(req map[string]bool) []string {
	var hit []string
	for _, k := range []string{"@context", "@type"} {
		if req[k] {
			hit = append(hit, k)
		}
	}
	return hit
}

// finding is one line: kind, file, and for STRIP the component.
type finding struct{ kind, file, detail, key string }

func check(rel string) []finding {
	loader := openapi3.NewLoader()
	loader.IsExternalRefsAllowed = true
	loader.Context = context.Background()
	loader.ReadFromURIFunc = read
	u, _ := url.Parse("https://schema.nfh.global/" + filepath.ToSlash(rel))
	doc, err := loader.LoadFromURI(u)
	if err != nil {
		e := strings.ReplaceAll(err.Error(), "\n", " | ")
		if len(e) > 400 {
			e = e[:400] + "..."
		}
		return []finding{{"LOAD-FAIL", rel, e, "LOAD-FAIL\t" + rel}}
	}
	var out []finding
	if doc.Components == nil {
		return nil
	}
	names := make([]string, 0, len(doc.Components.Schemas))
	for n := range doc.Components.Schemas {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		sr := doc.Components.Schemas[n]
		if sr == nil || sr.Value == nil {
			continue
		}
		hit := strippedKeys(topRequired(sr.Value, map[*openapi3.Schema]bool{}))
		for _, b := range choiceBranches(sr.Value) {
			if b != nil {
				hit = append(hit, strippedKeys(topRequired(b.Value, map[*openapi3.Schema]bool{}))...)
			}
		}
		if len(hit) > 0 {
			out = append(out, finding{"STRIP", rel, n + " requires " + strings.Join(uniq(hit), ","), "STRIP\t" + rel + "\t" + n})
		}
	}
	return out
}

func uniq(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func loadBaseline(p string) map[string]bool {
	b := map[string]bool{}
	f, err := os.Open(p)
	if err != nil {
		fmt.Fprintf(os.Stderr, "baseline %s: %v\n", p, err)
		os.Exit(2)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		switch {
		case parts[0] == "LOAD-FAIL" && len(parts) >= 2:
			b["LOAD-FAIL\t"+parts[1]] = true
		case parts[0] == "STRIP" && len(parts) >= 3:
			b["STRIP\t"+parts[1]+"\t"+parts[2]] = true
		}
	}
	return b
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: adapterload <siteRoot> <baseline.tsv>")
		os.Exit(2)
	}
	site = os.Args[1]
	baseline := loadBaseline(os.Args[2])
	files, _ := filepath.Glob(filepath.Join(site, "*", "*", "attributes.yaml"))
	sort.Strings(files)
	results := make([][]finding, len(files))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, f := range files {
		rel, _ := filepath.Rel(site, f)
		wg.Add(1)
		go func(i int, rel string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = check(rel)
		}(i, rel)
	}
	wg.Wait()

	var newLoad, newStrip, known []finding
	seen := map[string]bool{}
	for _, r := range results {
		for _, f := range r {
			seen[f.key] = true
			switch {
			case baseline[f.key]:
				known = append(known, f)
			case f.kind == "LOAD-FAIL":
				newLoad = append(newLoad, f)
			default:
				newStrip = append(newStrip, f)
			}
		}
	}
	var gone []string
	for k := range baseline {
		if !seen[k] {
			gone = append(gone, strings.ReplaceAll(k, "\t", " "))
		}
	}
	sort.Strings(gone)

	var md strings.Builder
	fmt.Fprintf(&md, "## Adapter load check\n\n%d files checked: %d new load failures, %d new STRIP findings, %d known (baseline), %d baseline entries now clean.\n\n", len(files), len(newLoad), len(newStrip), len(known), len(gone))
	section := func(title string, fs []finding) {
		if len(fs) == 0 {
			return
		}
		fmt.Fprintf(&md, "### %s\n\n", title)
		for _, f := range fs {
			fmt.Fprintf(&md, "- `%s`: %s\n", f.file, f.detail)
		}
		md.WriteString("\n")
	}
	section("New load failures (blocking: the adapter rejects every message that uses these files)", newLoad)
	section("New STRIP findings (reported only)", newStrip)
	section("Known failures (in the baseline)", known)
	if len(gone) > 0 {
		md.WriteString("### Baseline entries that now pass (remove them from baseline.tsv)\n\n")
		for _, g := range gone {
			fmt.Fprintf(&md, "- %s\n", g)
		}
		md.WriteString("\n")
	}
	fmt.Print(md.String())
	for _, env := range []string{"GITHUB_STEP_SUMMARY", "ADAPTERLOAD_REPORT"} {
		if p := os.Getenv(env); p != "" {
			if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				f.WriteString(md.String())
				f.Close()
			}
		}
	}
	if len(newLoad) > 0 {
		os.Exit(1)
	}
}
