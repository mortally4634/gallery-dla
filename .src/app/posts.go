package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	xhtml "golang.org/x/net/html"
)

// Folders of a save. Each one exists only if there is something in it.
const (
	mediaDir = "Media"    // full-size media
	postsDir = "Posts"    // one .json for every post
	metaDir  = "Metadata" // one .json for every media file
)

// post is one entry of a gallery, feed or thread.
type post struct {
	ID     string         `json:"id"`
	Author string         `json:"author"`
	Handle string         `json:"handle"`
	Avatar string         `json:"avatar"`
	Title  string         `json:"title"`
	Text   string         `json:"text"`
	Date   string         `json:"date"`
	Link   string         `json:"link"`
	Reply  string         `json:"reply"`  // ID of the post this one answers
	Quotes string         `json:"quotes"` // ID of the post this one quotes
	Repost bool           `json:"repost"`
	Stats  map[string]int `json:"stats"`

	id    int
	data  json.RawMessage
	files []string // relative to the save folder

	failed bool   // a file is missing
	avatar string // local copy, relative to the save folder
}

// view is how posts are presented.
type view struct {
	theme   string // auto, dark, light
	order   string // site, newest, oldest
	perPage int    // 0 for everything on one page
	export  string // off, txt, csv, all
}

func (v values) view() view {
	return view{v.get("theme"), v.get("order"), v.num("per-page"), v.get("export")}
}

// writePosts writes the data of every post and a readable page showing them
// with their media. It returns the paths of the files it made.
func writePosts(dir, name string, d *details, posts []*post, v view) ([]string, error) {
	made, err := writePostData(dir, posts)
	if err != nil {
		return made, err
	}

	shown := append([]*post{}, posts...)
	switch v.order {
	case "newest":
		sort.SliceStable(shown, func(i, j int) bool { return shown[i].Date > shown[j].Date })
	case "oldest":
		sort.SliceStable(shown, func(i, j int) bool { return shown[i].Date < shown[j].Date })
	}
	size := v.perPage
	if size <= 0 {
		size = len(shown)
	}
	count := (len(shown) + size - 1) / size
	pageName := func(n int) string {
		if n == 0 {
			return name
		}
		return fmt.Sprintf("%s-%d.html", strings.TrimSuffix(name, ".html"), n+1)
	}
	links := map[string]string{}
	for i, p := range shown {
		if p.ID != "" && links[p.ID] == "" {
			links[p.ID] = pageName(i/size) + "#" + anchor(p.ID)
		}
	}
	for n := 0; n < count; n++ {
		var b strings.Builder
		writeHead(&b, d, len(posts), v.theme)
		nav := pageLinks(n, count, pageName)
		b.WriteString(nav)
		for _, p := range shown[n*size : min((n+1)*size, len(shown))] {
			writePost(&b, dir, p, links)
		}
		b.WriteString(nav + "</main>\n")
		if err := os.WriteFile(filepath.Join(dir, pageName(n)), []byte(b.String()), 0o644); err != nil {
			return made, err
		}
		made = append(made, pageName(n))
	}

	for ext, write := range map[string]func(string, []*post) error{"txt": writeText, "csv": writeCSV} {
		if v.export == ext || v.export == "all" {
			if err := write(filepath.Join(dir, "posts."+ext), shown); err != nil {
				return made, err
			}
			made = append(made, "posts."+ext)
		}
	}
	return made, nil
}

// writePostData stores everything the site said about each post.
func writePostData(dir string, posts []*post) ([]string, error) {
	var made []string
	used := map[string]bool{}
	for i, p := range posts {
		base := strings.Trim(unsafeName.ReplaceAllString(p.ID, "_"), "._-")
		if len(base) > 100 {
			base = base[:100]
		}
		if base == "" {
			base = fmt.Sprintf("%04d", i+1)
		}
		name := base
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		used[strings.ToLower(name)] = true
		if err := writeJSON(filepath.Join(dir, postsDir, name+".json"), p.data, 0o644); err != nil {
			return made, err
		}
		made = append(made, postsDir+"/"+name+".json")
	}
	return made, nil
}

func anchor(id string) string { return "p" + unsafeName.ReplaceAllString(id, "_") }

func writeHead(b *strings.Builder, d *details, count int, theme string) {
	esc := html.EscapeString
	title := d.Title
	if title == "" {
		title = d.URL
	}
	scheme := "light dark"
	if theme == "dark" || theme == "light" {
		scheme = theme
	}
	about := fmt.Sprintf("Saved %s, %s", strings.Replace(d.SavedAt, "T", " ", 1), plural(count, "post"))
	if c := d.Changes; c != nil {
		about += ". " + c.String()
	}
	link := esc(d.URL)
	if safeLink(d.URL) != "" {
		link = `<a href="` + link + `">` + link + `</a>`
	}
	fmt.Fprintf(b, postsHead, offlineMP, esc(title), scheme, esc(title), link, esc(about))
}

func pageLinks(n, count int, name func(int) string) string {
	if count < 2 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<nav>")
	if n > 0 {
		fmt.Fprintf(&b, `<a href="%s">Previous</a> `, name(n-1))
	}
	fmt.Fprintf(&b, "Page %d of %d", n+1, count)
	if n < count-1 {
		fmt.Fprintf(&b, ` <a href="%s">Next</a>`, name(n+1))
	}
	b.WriteString("</nav>\n")
	return b.String()
}

func writePost(b *strings.Builder, dir string, p *post, links map[string]string) {
	esc := html.EscapeString
	b.WriteString("<article")
	if p.ID != "" {
		b.WriteString(` id="` + anchor(p.ID) + `"`)
	}
	b.WriteString(">\n")
	if p.avatar != "" {
		fmt.Fprintf(b, `<img class="avatar" src="%s" alt="">`, filePath(p.avatar))
	} else {
		initial := ""
		if r := []rune(strings.TrimSpace(firstSet(p.Author, p.Handle))); len(r) > 0 {
			initial = strings.ToUpper(string(r[0]))
		}
		b.WriteString(`<div class="avatar">` + esc(initial) + `</div>`)
	}
	b.WriteString("\n<div class=\"post\">\n")
	for _, ref := range []struct{ word, id string }{{"Reply to", p.Reply}, {"Quotes", p.Quotes}} {
		if ref.id == "" {
			continue
		}
		if to := links[ref.id]; to != "" {
			fmt.Fprintf(b, `<div class="ref">%s <a href="%s">this post</a></div>`+"\n", ref.word, to)
		} else {
			fmt.Fprintf(b, `<div class="ref">%s a post that is not in this save (%s)</div>`+"\n", ref.word, esc(ref.id))
		}
	}
	b.WriteString("<header>")
	if p.Author != "" {
		b.WriteString("<b>" + esc(p.Author) + "</b> ")
	}
	if p.Handle != "" && p.Handle != p.Author {
		b.WriteString("<span>@" + esc(p.Handle) + "</span> ")
	}
	if date := esc(p.Date); safeLink(p.Link) != "" {
		if date == "" {
			date = "original"
		}
		fmt.Fprintf(b, `<a href="%s">%s</a>`, esc(p.Link), date)
	} else {
		b.WriteString("<span>" + date + "</span>")
	}
	if p.Repost {
		b.WriteString(" <span>repost</span>")
	}
	b.WriteString("</header>\n")
	text := plainText(p.Text)
	if t := squeeze(p.Title); t != "" && !strings.HasPrefix(squeeze(text), strings.TrimSuffix(t, "…")) {
		b.WriteString("<h2>" + esc(t) + "</h2>\n")
	}
	if text != "" {
		b.WriteString("<p>" + linkify(text) + "</p>\n")
	}
	if len(p.files) > 0 {
		b.WriteString(`<div class="files">`)
		for _, f := range p.files {
			b.WriteString(embedFile(f, fileSize(filepath.Join(dir, filepath.FromSlash(f)))))
		}
		b.WriteString("</div>\n")
	}
	if parts := p.stats(); len(parts) > 0 {
		b.WriteString("<footer>" + strings.Join(parts, " · ") + "</footer>\n")
	}
	b.WriteString("</div>\n</article>\n")
}

var statNames = []string{"replies", "reposts", "likes", "views"}

func (p *post) stats() (parts []string) {
	for _, k := range statNames {
		if n := p.Stats[k]; n == 1 {
			parts = append(parts, "1 "+strings.Replace(strings.TrimSuffix(k, "s"), "replie", "reply", 1))
		} else if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, k))
		}
	}
	return
}

// writeText exports posts as plain text.
func writeText(path string, posts []*post) error {
	var b strings.Builder
	for _, p := range posts {
		fmt.Fprintf(&b, "[%s] %s", p.Date, p.Author)
		if p.Handle != "" && p.Handle != p.Author {
			b.WriteString(" (@" + p.Handle + ")")
		}
		b.WriteByte('\n')
		for _, s := range append([]string{p.Title, plainText(p.Text), p.Link}, p.files...) {
			if s != "" {
				b.WriteString(s + "\n")
			}
		}
		if parts := p.stats(); len(parts) > 0 {
			b.WriteString(strings.Join(parts, ", ") + "\n")
		}
		b.WriteByte('\n')
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// writeCSV exports posts as a table.
func writeCSV(path string, posts []*post) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	f.WriteString("\ufeff") // or Excel gets the encoding wrong
	w := csv.NewWriter(f)
	w.Write(append([]string{"id", "date", "author", "handle", "title", "text", "link", "files"}, statNames...))
	for _, p := range posts {
		row := []string{p.ID, p.Date, p.Author, p.Handle, p.Title, plainText(p.Text), p.Link, strings.Join(p.files, "\n")}
		for i := range row {
			// a spreadsheet would run text like =HYPERLINK(...) as a formula
			if row[i] != "" && strings.IndexByte("=+-@\t\r", row[i][0]) >= 0 {
				row[i] = "'" + row[i]
			}
		}
		for _, k := range statNames {
			row = append(row, strconv.Itoa(p.Stats[k]))
		}
		w.Write(row)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return f.Close()
}

const postsHead = `<!DOCTYPE html>
<meta charset="utf-8">%s
<meta name="viewport" content="width=device-width">
<title>%s</title>
<style>
:root { color-scheme: %s; --back: light-dark(#fff, #313338); --text: light-dark(#313338, #dbdee1); --name: light-dark(#060607, #f2f3f5); --dim: light-dark(#5c5e66, #949ba4); --link: light-dark(#006ce7, #00a8fc); --line: #8883; }
body { font: 16px/1.4 "gg sans", "Noto Sans", "Helvetica Neue", Helvetica, Arial, sans-serif; margin: 0; background: var(--back); color: var(--text); }
main { max-width: 760px; margin: 0 auto; padding: 24px 16px; }
a { color: var(--link); text-decoration: none; }
a:hover { text-decoration: underline; }
h1 { font-size: 22px; line-height: 1.3; margin: 0 0 4px; overflow-wrap: anywhere; color: var(--name); }
h2 { font-size: 17px; margin: 4px 0 0; color: var(--name); }
article { display: grid; grid-template-columns: 40px 1fr; gap: 16px; border-top: 1px solid var(--line); padding: 16px 0; }
article:target { background: #5865f21f; }
.avatar { width: 40px; height: 40px; border-radius: 50%%; object-fit: cover; }
div.avatar { background: #5865f2; color: #fff; display: grid; place-items: center; font-size: 18px; }
.post { min-width: 0; }
header b { color: var(--name); }
.about, .ref, nav, header span, header a, footer { color: var(--dim); font-size: 14px; overflow-wrap: anywhere; }
.about { margin: 0 0 24px; }
nav { padding: 12px 0; }
article p { white-space: pre-wrap; overflow-wrap: anywhere; margin: 4px 0 0; }
.files { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 8px; margin-top: 8px; align-items: start; }
.files img, .files video { display: block; width: 100%%; border-radius: 8px; }
.files audio { width: 100%%; }
.files .other { border: 1px solid var(--line); border-radius: 8px; padding: 10px; overflow-wrap: anywhere; }
footer { margin-top: 8px; }
</style>
<main>
<h1>%s</h1>
<p class="about">%s<br>%s</p>
`

// filePath makes a path usable in a page.
func filePath(f string) string {
	parts := strings.Split(f, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return html.EscapeString(strings.Join(parts, "/"))
}

func embedFile(f string, size int64) string {
	src := filePath(f)
	switch strings.ToLower(path.Ext(f)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".svg", ".bmp":
		return fmt.Sprintf(`<a href="%s"><img src="%s" loading="lazy" alt=""></a>`, src, src)
	case ".mp4", ".webm", ".mov", ".m4v", ".mkv":
		// not every browser plays every one of these
		return fmt.Sprintf(`<div><video src="%s" controls preload="metadata"></video><small><a href="%s">%s</a> %s</small></div>`, src, src, html.EscapeString(path.Base(f)), formatBytes(max(size, 0)))
	case ".mp3", ".m4a", ".ogg", ".opus", ".wav", ".flac", ".aac":
		return fmt.Sprintf(`<audio src="%s" controls preload="none"></audio>`, src)
	}
	return fmt.Sprintf(`<div class="other"><a href="%s">%s</a> %s</div>`, src, html.EscapeString(path.Base(f)), formatBytes(max(size, 0)))
}

func safeLink(s string) string {
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") {
		return s
	}
	return ""
}

var (
	looksHTML = regexp.MustCompile(`(?i)<(p|br|a|div|span|h[1-6]|ul|ol|li|img|blockquote|b|i|em|strong)\b[^>]*>`)
	webLink   = regexp.MustCompile(`https?://[^\s<>"]+[^\s<>"'.,;:!?)\]}]`)
	manyLines = regexp.MustCompile(`\n\s*\n\s*(\n\s*)+`)
)

// plainText drops all markup from a post, keeping its line breaks.
func plainText(s string) string {
	if !looksHTML.MatchString(s) {
		return strings.TrimSpace(s)
	}
	var b strings.Builder
	z := xhtml.NewTokenizer(strings.NewReader(s))
	hidden := ""
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			break
		}
		switch tt {
		case xhtml.TextToken:
			if hidden == "" {
				b.WriteString(html.UnescapeString(string(z.Raw())))
			}
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken, xhtml.EndTagToken:
			name, _ := z.TagName()
			switch tag := string(name); tag {
			case "script", "style":
				if hidden = ""; tt == xhtml.StartTagToken {
					hidden = tag
				}
			case "br":
				b.WriteByte('\n')
			case "p", "div", "li", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6":
				if tt == xhtml.EndTagToken {
					b.WriteByte('\n')
				}
			}
		}
	}
	return strings.TrimSpace(manyLines.ReplaceAllString(b.String(), "\n\n"))
}

func linkify(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range webLink.FindAllStringIndex(s, -1) {
		b.WriteString(html.EscapeString(s[last:m[0]]))
		link := html.EscapeString(s[m[0]:m[1]])
		b.WriteString(`<a href="` + link + `">` + link + `</a>`)
		last = m[1]
	}
	b.WriteString(html.EscapeString(s[last:]))
	return b.String()
}
