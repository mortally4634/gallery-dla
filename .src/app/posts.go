package main

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	xhtml "golang.org/x/net/html"
)

// post is one entry of a gallery, feed or thread.
type post struct {
	Author string         `json:"author"`
	Handle string         `json:"handle"`
	Title  string         `json:"title"`
	Text   string         `json:"text"`
	Date   string         `json:"date"`
	Link   string         `json:"link"`
	Stats  map[string]int `json:"stats"`

	id    int
	data  json.RawMessage
	files []string // relative to the save folder

	failed bool // a file is missing
}

// writePosts creates a page showing posts and their media, and posts.json
// with everything the site said about them.
func writePosts(dir, name string, d *details, posts []*post) error {
	sort.Slice(posts, func(i, j int) bool { return posts[i].id < posts[j].id })

	raw := make([]json.RawMessage, len(posts))
	for i, p := range posts {
		raw[i] = p.data
	}
	if err := writeJSON(filepath.Join(dir, "posts.json"), raw, 0o644); err != nil {
		return err
	}

	var b strings.Builder
	esc := html.EscapeString
	title := d.Title
	if title == "" {
		title = d.URL
	}
	fmt.Fprintf(&b, postsHead, offlineMP, esc(title), esc(title), esc(safeLink(d.URL)), esc(d.URL), esc(strings.Replace(d.SavedAt, "T", " ", 1)), plural(len(posts), "post"))
	for _, p := range posts {
		b.WriteString("<article>\n<header>")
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
			fmt.Fprintf(&b, `<a href="%s">%s</a>`, esc(p.Link), date)
		} else {
			b.WriteString("<span>" + date + "</span>")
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
				b.WriteString(embedFile(f))
			}
			b.WriteString("</div>\n")
		}
		if len(p.Stats) > 0 {
			var parts []string
			for _, k := range []string{"replies", "reposts", "likes", "views"} {
				if n := p.Stats[k]; n > 0 {
					parts = append(parts, fmt.Sprintf("%d %s", n, k))
				}
			}
			b.WriteString("<footer>" + strings.Join(parts, " · ") + "</footer>\n")
		}
		b.WriteString("</article>\n")
	}
	b.WriteString("</main>\n")
	return os.WriteFile(filepath.Join(dir, name), []byte(b.String()), 0o644)
}

const postsHead = `<!DOCTYPE html>
<meta charset="utf-8">%s
<meta name="viewport" content="width=device-width">
<title>%s</title>
<style>
:root { color-scheme: light dark; --line: #8884; --dim: light-dark(#666, #999); }
body { font: 16px/1.5 system-ui, sans-serif; margin: 0; }
main { max-width: 640px; margin: 0 auto; padding: 24px 16px; }
h1 { font-size: 22px; line-height: 1.3; margin: 0 0 4px; overflow-wrap: anywhere; }
h2 { font-size: 17px; margin: 8px 0 0; }
article { border-top: 1px solid var(--line); padding: 16px 0; }
.about, header span, header a, footer { color: var(--dim); font-size: 14px; overflow-wrap: anywhere; }
.about { margin: 0 0 24px; }
article p { white-space: pre-wrap; overflow-wrap: anywhere; margin: 8px 0 0; }
.files { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 8px; margin-top: 12px; align-items: start; }
.files img, .files video { display: block; width: 100%%; border-radius: 8px; }
.files audio { width: 100%%; }
footer { margin-top: 8px; }
</style>
<main>
<h1>%s</h1>
<p class="about"><a href="%s">%s</a><br>Saved %s, %s</p>
`

func embedFile(f string) string {
	parts := strings.Split(f, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	src := html.EscapeString(strings.Join(parts, "/"))
	switch strings.ToLower(path.Ext(f)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".svg", ".bmp":
		return fmt.Sprintf(`<a href="%s"><img src="%s" loading="lazy" alt=""></a>`, src, src)
	case ".mp4", ".webm", ".mov", ".m4v", ".mkv":
		return fmt.Sprintf(`<video src="%s" controls preload="metadata"></video>`, src)
	case ".mp3", ".m4a", ".ogg", ".opus", ".wav", ".flac", ".aac":
		return fmt.Sprintf(`<audio src="%s" controls preload="none"></audio>`, src)
	}
	return fmt.Sprintf(`<a href="%s">%s</a>`, src, html.EscapeString(path.Base(f)))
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
