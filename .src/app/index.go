package main

import (
	"fmt"
	"html"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

// postRef remembers a post in details.json, to notice later changes.
type postRef struct {
	ID   string `json:"id"`
	Text string `json:"text_hash"`
}

// changes compares a save with earlier ones of the same link.
type changes struct {
	Since  string   `json:"since"`
	New    []string `json:"new,omitempty"`    // in no earlier save
	Edited []string `json:"edited,omitempty"` // with another text than last time
	Gone   []string `json:"gone,omitempty"`   // in the last save, but not listed any more
}

func (c *changes) String() string {
	var parts []string
	for _, p := range []struct {
		word string
		ids  []string
	}{{"new", c.New}, {"edited", c.Edited}, {"gone", c.Gone}} {
		if len(p.ids) > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", len(p.ids), p.word))
		}
	}
	if len(parts) == 0 {
		parts = []string{"Nothing changed"}
	}
	since := strings.Replace(c.Since, "T", " ", 1)
	if len(since) > 16 {
		since = since[:16]
	}
	return strings.Join(parts, ", ") + " since " + since
}

// Settings that decide which posts a save contains, and those of them that
// cut a feed short.
var (
	contentSettings = []string{"mode", "replies", "text-posts", "reposts", "own-replies", "quoted"}
	limitSettings   = []string{"range", "posts", "after", "before", "tags", "no-tags", "filter", "extra"}
)

// contentOptions describes which posts a save was meant to contain. It is
// nil if the feed was cut short.
func contentOptions(v values, extra []string) map[string]string {
	if len(extra) > 0 {
		return nil
	}
	for _, key := range limitSettings {
		if v.get(key) != "" {
			return nil
		}
	}
	out := map[string]string{}
	for _, key := range contentSettings {
		out[key] = v.get(key)
	}
	return out
}

func postRefs(posts []*post) []postRef {
	var refs []postRef
	seen := map[string]bool{}
	for _, p := range posts {
		if p.ID != "" && !seen[p.ID] {
			seen[p.ID] = true
			refs = append(refs, postRef{p.ID, hashString(p.Title + "\n" + p.Text)[:16]})
		}
	}
	return refs
}

// compareSaves looks at earlier saves of the same page next to dir. It
// returns nil if there are none with posts.
func compareSaves(dir string, d *details) *changes {
	if len(d.Posts) == 0 {
		return nil
	}
	parent := globEscape(filepath.Dir(dir))
	older, _ := filepath.Glob(filepath.Join(parent, "*", "details.json"))
	page := pageKey(d.URL)
	// version 1.4.0 made folders for the site and page everywhere
	more, _ := filepath.Glob(filepath.Join(parent, globEscape(filepath.FromSlash(page)), "*", "details.json"))
	older = append(older, more...)
	sortSaves(older)
	var last *details
	known := map[string]string{} // text as of the latest save with the post
	read := 0
	for _, file := range older {
		if filepath.Dir(file) == dir || read == 50 {
			continue
		}
		var o details
		if readJSON(file, &o) != nil || len(o.Posts) == 0 || pageKey(o.URL) != page {
			continue
		}
		read++
		if last == nil {
			last = &o
		}
		for _, p := range o.Posts {
			if _, ok := known[p.ID]; !ok {
				known[p.ID] = p.Text
			}
		}
	}
	if last == nil {
		return nil
	}
	c := &changes{Since: last.SavedAt}
	now := map[string]bool{}
	for _, p := range d.Posts {
		now[p.ID] = true
		if text, ok := known[p.ID]; !ok {
			c.New = append(c.New, p.ID)
		} else if text != p.Text {
			c.Edited = append(c.Edited, p.ID)
		}
	}
	// only two whole feeds can tell that a post is gone
	if d.Complete && last.Complete && d.Cookies == last.Cookies &&
		d.Content != nil && reflect.DeepEqual(d.Content, last.Content) {
		for _, p := range last.Posts {
			if !now[p.ID] {
				c.Gone = append(c.Gone, p.ID)
			}
		}
	}
	return c
}

func globEscape(s string) string {
	if filepath.Separator == '\\' {
		return s // no escaping on Windows
	}
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(s)
}

// sortSaves puts the newest first. Paths are those of details.json files.
func sortSaves(files []string) {
	stamp := func(f string) string { return filepath.Base(filepath.Dir(f)) }
	sort.Slice(files, func(i, j int) bool { return stamp(files[i]) > stamp(files[j]) })
}

// indexEntry is one save in the archive's index page.
type indexEntry struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Author  string `json:"author"`
	SavedAt string `json:"saved_at"`
	Open    string `json:"open"`
	Posts   int    `json:"posts"`
	Files   int    `json:"files"`
	Size    int64  `json:"size"`
	Partial bool   `json:"partial"`
	Changes string `json:"changes"`
}

const indexMark = `<meta name="generator" content="gallery-dla">`

// writeIndex updates the page listing everything in an archive folder and
// returns its path. An index.html made by something else is left alone.
func writeIndex(root string, st *store) (string, error) {
	dest := filepath.Join(root, "index.html")
	if b, err := os.ReadFile(dest); err == nil && !strings.Contains(string(b[:min(len(b), 1000)]), indexMark) {
		return "", fmt.Errorf("%s was not made by gallery-dla", dest)
	}
	files, _ := filepath.Glob(filepath.Join(globEscape(root), "*", "*", "*", "details.json"))
	direct, _ := filepath.Glob(filepath.Join(globEscape(root), "*", "details.json"))
	files = append(files, direct...)
	sortSaves(files)

	// reading every details.json again would be slow in a large archive
	cacheFile := filepath.Join(st.dir, "index-"+hashString(root)[:12]+".json")
	old, entries := map[string]indexEntry{}, map[string]indexEntry{}
	readJSON(cacheFile, &old)
	var order []string // pages, latest save first
	saves := map[string][]string{}
	for _, f := range files {
		rel, err := filepath.Rel(root, filepath.Dir(f))
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		e, ok := old[rel]
		if !ok {
			var d details
			if readJSON(f, &d) != nil || d.SavedAt == "" {
				continue
			}
			e = indexEntry{URL: d.URL, Title: d.Title, Author: d.Author, SavedAt: d.SavedAt, Open: d.Open,
				Posts: len(d.Posts), Files: len(d.Files), Partial: !d.Complete}
			for _, fi := range d.Files {
				e.Size += fi.Size
			}
			if d.Changes != nil {
				e.Changes = d.Changes.String()
			}
		}
		entries[rel] = e
		page := pageKey(e.URL)
		if saves[page] == nil {
			order = append(order, page)
		}
		saves[page] = append(saves[page], rel)
	}
	if err := writeJSON(cacheFile, entries, 0o644); err != nil {
		return "", err
	}

	esc := html.EscapeString
	var b strings.Builder
	fmt.Fprintf(&b, indexHead, indexMark, offlineMP, plural(len(order), "page"), plural(len(entries), "save"))
	for _, page := range order {
		e := entries[saves[page][0]]
		title := firstSet(e.Title, e.URL)
		fmt.Fprintf(&b, "<article>\n<h2><a href=\"%s\">%s</a></h2>\n", savePath(saves[page][0], e), esc(shorten(title, 120)))
		if safeLink(e.URL) != "" {
			fmt.Fprintf(&b, "<div><a class=\"dim\" href=\"%s\">%s</a></div>\n", esc(e.URL), esc(e.URL))
		} else {
			fmt.Fprintf(&b, "<div class=\"dim\">%s</div>\n", esc(e.URL))
		}
		b.WriteString("<ul>\n")
		for _, rel := range saves[page] {
			e := entries[rel]
			about := []string{plural(e.Files, "file"), formatBytes(e.Size)}
			if e.Posts > 0 {
				about = append([]string{plural(e.Posts, "post")}, about...)
			}
			if e.Changes != "" {
				about = append(about, e.Changes)
			}
			if e.Partial {
				about = append(about, "incomplete")
			}
			fmt.Fprintf(&b, "<li><a href=\"%s\">%s</a> <span class=\"dim\">%s</span></li>\n", savePath(rel, e),
				esc(strings.Replace(path.Base(rel), "_", " ", 1)), esc(strings.Join(about, " · ")))
		}
		b.WriteString("</ul>\n</article>\n")
	}
	b.WriteString("</main>\n")
	return dest, writeFile(dest, []byte(b.String()), 0o644)
}

// savePath is the address of a save's main page, seen from the index.
func savePath(rel string, e indexEntry) string {
	if e.Open != "" && filepath.IsLocal(filepath.FromSlash(e.Open)) {
		rel += "/" + e.Open
	} else {
		rel += "/"
	}
	return filePath(rel)
}

const indexHead = `<!DOCTYPE html>
<meta charset="utf-8">%s%s
<meta name="viewport" content="width=device-width">
<title>Archive</title>
<style>
:root { color-scheme: light dark; --back: light-dark(#fff, #313338); --text: light-dark(#313338, #dbdee1); --dim: light-dark(#5c5e66, #949ba4); --link: light-dark(#006ce7, #00a8fc); }
body { font: 16px/1.5 "gg sans", "Noto Sans", "Helvetica Neue", Helvetica, Arial, sans-serif; margin: 0; background: var(--back); color: var(--text); }
main { max-width: 760px; margin: 0 auto; padding: 24px 16px; }
a { color: var(--link); text-decoration: none; }
a:hover { text-decoration: underline; }
h1 { font-size: 22px; margin: 0; }
h2 { font-size: 17px; margin: 0; }
article { border-top: 1px solid #8883; padding: 16px 0; overflow-wrap: anywhere; }
ul { margin: 4px 0 0; padding-left: 20px; }
.dim { color: var(--dim); font-size: 14px; }
</style>
<main>
<h1>Archive</h1>
<p class="dim">%s, %s</p>
`
