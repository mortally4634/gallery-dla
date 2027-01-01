package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// refs stands in for local file names that are not known until every
// download has finished.
type refs struct {
	nonce string
	list  []pendingRef
}

type pendingRef struct {
	res      *resource
	prefix   string // folder of the file, relative to the referring document
	fragment string
	fallback string // used when the download failed, inserted as it is
}

func newRefs() *refs {
	b := make([]byte, 8)
	rand.Read(b)
	return &refs{nonce: "gdla" + hex.EncodeToString(b) + "x"}
}

func (r *refs) add(p pendingRef) string {
	r.list = append(r.list, p)
	return r.nonce + strconv.Itoa(len(r.list)-1) + "z"
}

// resolve replaces all stand-ins in doc.
func (r *refs) resolve(doc string) []byte {
	var out bytes.Buffer
	out.Grow(len(doc))
	for {
		i := strings.Index(doc, r.nonce)
		if i < 0 {
			out.WriteString(doc)
			return out.Bytes()
		}
		out.WriteString(doc[:i])
		doc = doc[i+len(r.nonce):]
		end := strings.IndexByte(doc, 'z')
		n, _ := strconv.Atoi(doc[:end])
		doc = doc[end+1:]
		if p := r.list[n]; p.res.err == nil {
			out.WriteString(p.prefix + p.res.name + p.fragment)
		} else {
			out.WriteString(p.fallback)
		}
	}
}

// pageInfo is what a page says about itself.
type pageInfo struct {
	Title       string `json:"title,omitempty"`
	Author      string `json:"author,omitempty"`
	Description string `json:"description,omitempty"`
	Published   string `json:"published,omitempty"`
	Site        string `json:"site,omitempty"`
}

type htmlOptions struct {
	scripts bool // keep JavaScript
	linked  bool // also fetch files the page links to
}

const (
	noFile    = "data:,"
	noSrcset  = "Files/missing"
	filesDir  = "Files/"
	offlineMP = `<meta http-equiv="Content-Security-Policy" content="default-src 'self' file: data: blob: 'unsafe-inline'; script-src 'none'">`
)

var linkedFile = regexp.MustCompile(`(?i)\.(jpe?g|png|gif|webp|avif|svg|bmp|tiff?|mp4|webm|mkv|mov|m4v|mp3|ogg|opus|wav|flac|m4a|pdf|epub|cbz|zip|rar|7z|tar|gz|xz|txt|csv|docx?|xlsx?|pptx?)$`)

type rewriter struct {
	base   *url.URL
	opts   htmlOptions
	fetch  func(addr string, stylesheet bool) *resource
	refs   *refs
	out    strings.Builder
	info   pageInfo
	embeds []string // frames, which are not saved
	headed bool
	text   int  // characters of visible text
	lazy   bool // the last image was shown by promoting a lazy address
}

// rewriteHTML turns a page (as UTF-8) into its offline form, requesting every
// file it needs through fetch. The result still contains stand-ins from refs.
func rewriteHTML(page string, base *url.URL, opts htmlOptions, rf *refs,
	fetch func(string, bool) *resource) *rewriter {

	w := &rewriter{base: base, opts: opts, fetch: fetch, refs: rf}
	w.out.Grow(len(page) + len(page)/8)
	z := html.NewTokenizer(strings.NewReader(page))
	inside := "" // raw text element being read
	ldjson := false

	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			w.out.Write(z.Raw())
			break
		}
		raw := string(z.Raw()) // TagName changes the underlying bytes
		switch tt {
		case html.TextToken:
			switch inside {
			case "script":
				if ldjson {
					w.readLDJSON(raw)
				}
				if opts.scripts {
					w.out.WriteString(raw)
				}
			case "style":
				w.out.WriteString(w.css(raw))
			case "title":
				if w.info.Title == "" {
					w.info.Title = squeeze(html.UnescapeString(raw))
				}
				w.out.WriteString(raw)
			default:
				w.text += len(squeeze(raw))
				w.out.WriteString(raw)
			}

		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := z.TagName()
			tag := string(name)
			var attrs []html.Attribute
			for more {
				var k, v []byte
				k, v, more = z.TagAttr()
				attrs = append(attrs, html.Attribute{Key: string(k), Val: string(v)})
			}
			if tt == html.StartTagToken {
				switch tag {
				case "script", "style", "title":
					inside = tag
					ldjson = tag == "script" && strings.Contains(attr(attrs, "type"), "ld+json")
				}
			}
			if tag == "noscript" && !opts.scripts && !w.lazy {
				// show what the page offers to browsers without scripts
				z.NextIsNotRawText()
				continue
			}
			w.start(tag, attrs, raw, tt == html.SelfClosingTagToken)

		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if tag == inside {
				inside = ""
			}
			if !opts.scripts && (tag == "script" || tag == "noscript" && !w.lazy) {
				continue
			}
			w.out.WriteString(raw)

		default:
			w.out.WriteString(raw)
		}
	}
	return w
}

func (w *rewriter) head() {
	if w.headed {
		return
	}
	w.headed = true
	w.out.WriteString(`<meta charset="utf-8">`)
	if !w.opts.scripts {
		w.out.WriteString(offlineMP)
	}
}

func (w *rewriter) start(tag string, attrs []html.Attribute, raw string, selfClosing bool) {
	switch tag {
	case "html":
		w.out.WriteString(raw)
		return
	case "head":
		w.out.WriteString(raw)
		w.head()
		return
	}
	w.head()

	changed := false
	set := func(key, val string) {
		changed = true
		for i := range attrs {
			if attrs[i].Key == key {
				attrs[i].Val = val
				return
			}
		}
		attrs = append(attrs, html.Attribute{Key: key, Val: val})
	}
	remove := func(keys ...string) {
		kept := attrs[:0:0]
		for _, a := range attrs {
			if contains(keys, a.Key) {
				changed = true
			} else {
				kept = append(kept, a)
			}
		}
		attrs = kept
	}
	file := func(key string) {
		if v := attr(attrs, key); v != "" {
			set(key, w.file(v, false, filesDir, noFile))
		}
	}

	switch tag {
	case "script":
		if !w.opts.scripts {
			return
		}
		file("src")
		remove("integrity", "crossorigin", "nonce")
	case "base":
		if u, err := w.base.Parse(strings.TrimSpace(attr(attrs, "href"))); err == nil {
			w.base = u
		}
		return
	case "meta":
		w.readMeta(attrs)
		if attr(attrs, "charset") != "" {
			return
		}
		switch strings.ToLower(attr(attrs, "http-equiv")) {
		case "refresh", "content-type", "content-security-policy", "set-cookie":
			return
		}
	case "link":
		rel := strings.ToLower(attr(attrs, "rel"))
		onload := attr(attrs, "onload")
		if strings.Contains(rel, "preload") && attr(attrs, "as") == "style" && strings.Contains(onload, "rel") {
			rel = "stylesheet"
			set("rel", rel)
		}
		switch {
		case strings.Contains(rel, "stylesheet"):
			if v := attr(attrs, "href"); v != "" {
				set("href", w.file(v, true, filesDir, noFile))
			}
			if strings.Contains(onload, "media") && !w.opts.scripts {
				set("media", "all")
			}
		case strings.Contains(rel, "icon"):
			file("href")
		case strings.Contains(rel, "pre") || strings.Contains(rel, "manifest"):
			return // only useful online
		default:
			if v := attr(attrs, "href"); v != "" {
				set("href", w.absolute(v))
			}
		}
		remove("integrity", "crossorigin", "nonce")
	case "img", "source", "video", "audio", "track", "embed", "input", "image", "use", "object", "body", "table", "td", "th":
		w.promoteLazy(tag, attrs, set)
		for _, key := range []string{"src", "poster", "data", "background"} {
			if key == "data" && tag != "object" || key == "src" && tag == "body" {
				continue
			}
			file(key)
		}
		for _, key := range []string{"href", "xlink:href"} {
			if (tag == "image" || tag == "use") && !strings.HasPrefix(attr(attrs, key), "#") {
				file(key)
			}
		}
		if v := attr(attrs, "srcset"); v != "" {
			set("srcset", w.srcset(v))
		}
		remove("crossorigin", "integrity")
	case "iframe", "frame":
		if v := attr(attrs, "src"); v != "" && !strings.HasPrefix(v, "about:") {
			w.embeds = append(w.embeds, w.absolute(v))
			set("src", "about:blank")
		}
	case "a", "area":
		if v := strings.TrimSpace(attr(attrs, "href")); v != "" {
			abs := w.absolute(v)
			if w.opts.linked && strings.HasPrefix(abs, "http") {
				if u, err := url.Parse(abs); err == nil && linkedFile.MatchString(u.Path) {
					abs = w.file(v, false, filesDir, html.EscapeString(abs))
				}
			}
			if abs != v {
				set("href", abs)
			}
		}
		remove("ping")
	case "form":
		if v := attr(attrs, "action"); v != "" {
			set("action", w.absolute(v))
		}
	}

	if v := attr(attrs, "style"); strings.Contains(strings.ToLower(v), "url(") {
		set("style", w.css(v))
	}
	if !w.opts.scripts {
		kept := attrs[:0:0]
		for _, a := range attrs {
			if strings.HasPrefix(a.Key, "on") ||
				hasFold(strings.TrimSpace(a.Val), "javascript:") {
				changed = true
				continue
			}
			kept = append(kept, a)
		}
		attrs = kept
	}

	if !changed {
		w.out.WriteString(raw)
		return
	}
	w.out.WriteString("<" + tag)
	for _, a := range attrs {
		w.out.WriteString(" " + a.Key + `="` + html.EscapeString(a.Val) + `"`)
	}
	if selfClosing {
		w.out.WriteString(" /")
	}
	w.out.WriteByte('>')
}

// promoteLazy shows images that scripts would only have loaded on scrolling.
func (w *rewriter) promoteLazy(tag string, attrs []html.Attribute, set func(k, v string)) {
	if w.opts.scripts || tag != "img" && tag != "source" && tag != "video" {
		return
	}
	w.lazy = false
	for _, key := range []string{"data-src", "data-original", "data-lazy-src", "data-lazy"} {
		if v := attr(attrs, key); v != "" && !strings.ContainsAny(v, " {") {
			set("src", v)
			w.lazy = true
			break
		}
	}
	for _, key := range []string{"data-srcset", "data-lazy-srcset"} {
		if v := attr(attrs, key); v != "" {
			set("srcset", v)
			w.lazy = true
			break
		}
	}
}

// file requests an address and returns a stand-in for the local copy.
func (w *rewriter) file(addr string, stylesheet bool, prefix, fallback string) string {
	u := w.parse(addr)
	if u == nil {
		return addr
	}
	fragment := ""
	if u.Fragment != "" {
		fragment = "#" + u.EscapedFragment()
		u.Fragment, u.RawFragment = "", ""
	}
	return w.refs.add(pendingRef{w.fetch(u.String(), stylesheet), prefix, fragment, fallback})
}

func (w *rewriter) css(src string) string {
	return rewriteCSS(src, func(addr string, stylesheet bool) string {
		return w.file(addr, stylesheet, filesDir, noFile)
	})
}

// parse returns the full address, or nil if there is nothing to download.
func (w *rewriter) parse(addr string) *url.URL { return parseRef(w.base, addr) }

func parseRef(base *url.URL, addr string) *url.URL {
	addr = strings.TrimSpace(addr)
	if addr == "" || addr[0] == '#' {
		return nil
	}
	addr = strings.NewReplacer("\n", "", "\r", "", "\t", "", " ", "%20").Replace(addr)
	u, err := base.Parse(addr)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil
	}
	return u
}

func (w *rewriter) absolute(addr string) string {
	if u := w.parse(addr); u != nil {
		return u.String()
	}
	return addr
}

func (w *rewriter) srcset(v string) string {
	var out []string
	for v != "" {
		v = strings.TrimLeft(v, " \t\r\n\f,")
		if v == "" {
			break
		}
		end := strings.IndexAny(v, " \t\r\n\f")
		if end < 0 {
			end = len(v)
		}
		addr, rest := v[:end], v[end:]
		descriptor := ""
		if trimmed := strings.TrimRight(addr, ","); trimmed != addr {
			addr = trimmed
		} else if comma := strings.IndexByte(rest, ','); comma >= 0 {
			descriptor, rest = rest[:comma], rest[comma+1:]
		} else {
			descriptor, rest = rest, ""
		}
		v = rest
		out = append(out, strings.TrimSpace(
			w.file(addr, false, filesDir, noSrcset)+" "+strings.TrimSpace(descriptor)))
	}
	return strings.Join(out, ", ")
}

func (w *rewriter) readMeta(attrs []html.Attribute) {
	name := strings.ToLower(attr(attrs, "property"))
	if name == "" {
		name = strings.ToLower(attr(attrs, "name"))
	}
	v := squeeze(attr(attrs, "content"))
	if v == "" {
		return
	}
	fill := func(dst *string) {
		if *dst == "" {
			*dst = v
		}
	}
	switch name {
	case "og:title", "twitter:title":
		fill(&w.info.Title)
	case "author", "article:author", "dc.creator", "twitter:creator":
		if !strings.HasPrefix(v, "http") {
			fill(&w.info.Author)
		}
	case "description", "og:description":
		fill(&w.info.Description)
	case "article:published_time", "date", "dc.date", "datepublished":
		fill(&w.info.Published)
	case "og:site_name":
		fill(&w.info.Site)
	}
}

func (w *rewriter) readLDJSON(src string) {
	var data any
	if json.Unmarshal([]byte(src), &data) != nil {
		return
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 4 {
			return
		}
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e, depth+1)
			}
		case map[string]any:
			if s, ok := v["datePublished"].(string); ok && w.info.Published == "" {
				w.info.Published = s
			}
			if w.info.Author == "" {
				w.info.Author = ldName(v["author"])
			}
			walk(v["@graph"], depth+1)
		}
	}
	walk(data, 0)
}

func ldName(v any) string {
	switch v := v.(type) {
	case string:
		return squeeze(v)
	case map[string]any:
		return ldName(v["name"])
	case []any:
		var names []string
		for _, e := range v {
			if n := ldName(e); n != "" {
				names = append(names, n)
			}
		}
		return strings.Join(names, ", ")
	}
	return ""
}

func attr(attrs []html.Attribute, key string) string {
	for _, a := range attrs {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

func squeeze(s string) string { return strings.Join(strings.Fields(s), " ") }

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// localName builds a readable, unique file name for an address.
func localName(u *url.URL, ext string) string {
	base := path.Base(u.Path)
	if base == "/" || base == "." {
		base = u.Hostname()
	}
	base = strings.TrimSuffix(base, path.Ext(base))
	base = strings.Trim(unsafeName.ReplaceAllString(base, "_"), "._-")
	if len(base) > 40 {
		base = base[:40]
	}
	if base == "" {
		base = "file"
	}
	return base + "-" + hashString(u.String())[:8] + ext
}
