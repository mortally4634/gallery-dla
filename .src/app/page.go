package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/html/charset"
)

const maxPage = 64 << 20

// resource is one file a page needs.
type resource struct {
	url        string
	stylesheet bool

	// set once the download has finished
	name   string
	sha    string
	size   int64
	ctype  string
	reused bool
	css    string // stylesheet text with stand-ins
	err    error
}

type pageOptions struct {
	log func(part, format string, args ...any) // may be nil
	htmlOptions
	threads int
	retries int
	maxFile int64 // 0 for no limit
	refetch bool
	agent   string
	onion   bool
	// how long to wait for the page itself if the site limits requests
	patience time.Duration
	// renew gets newer cookies, if there are any. It may be nil.
	renew func() bool
}

// pageSaver downloads one page and everything it displays.
type pageSaver struct {
	ctx    context.Context
	client *http.Client
	store  *store
	dir    string
	opts   pageOptions

	final *url.URL
	refs  *refs // page
	css   *refs // stylesheets

	mu    sync.Mutex
	known map[string]*resource
	order []*resource
	wg    sync.WaitGroup
	slots chan struct{}

	done  atomic.Int64
	total atomic.Int64
	bytes atomic.Int64
}

type pageResult struct {
	info   pageInfo
	status int
	ctype  string
	final  string
	main   string // file to open
	text   int    // amount of visible text
	embeds []string
}

func (p *pageSaver) headers(accept string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", p.opts.agent)
	h.Set("Accept", accept)
	h.Set("Accept-Language", "en-US,en;q=0.5")
	return h
}

// save fetches addr. A page is stored with everything it shows, any other
// kind of file as it is.
func (p *pageSaver) save(addr string) (*pageResult, error) {
	renewed := 0
	for try := 0; ; try++ {
		res, err := p.saveOnce(addr)
		if p.ctx.Err() != nil {
			return res, err
		}
		if refusedLogin(err) && renewed < 2 && p.opts.renew != nil && p.opts.renew() {
			renewed++
		} else if !isCutShort(err) || try >= min(p.opts.retries, 2) {
			return res, err
		}
		p.order = nil
		p.done.Store(0)
		p.total.Store(0)
	}
}

// refusedLogin tells if newer cookies could help.
func refusedLogin(err error) bool {
	var refused *fetchError
	return errors.Is(err, errLogin) ||
		errors.As(err, &refused) && (refused.status == 401 || refused.status == 403)
}

func (p *pageSaver) saveOnce(addr string) (*pageResult, error) {
	ctx := p.ctx
	if p.opts.patience > 0 {
		ctx = patient(ctx, p.opts.patience)
	}
	h := p.headers("text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	h.Set("Upgrade-Insecure-Requests", "1")
	resp, err := get(ctx, p.client, addr, h, p.opts.retries)
	var refused *fetchError
	if errors.As(err, &refused) && p.opts.agent == defaultUA &&
		(refused.status == 403 || refused.status == 406 || refused.status == 419) {
		// some sites refuse a browser name that does not match the connection
		p.opts.agent = honestUA
		h.Set("User-Agent", honestUA)
		resp, err = get(ctx, p.client, addr, h, p.opts.retries)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	p.final = resp.Request.URL
	p.log("page", "%s answered %s", logURL(p.final.String()), resp.Status)
	ctype, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	res := &pageResult{status: resp.StatusCode, ctype: ctype, final: cleanURL(p.final.String())}

	if ctype != "" && ctype != "text/html" && ctype != "application/xhtml+xml" {
		r := &resource{url: p.final.String()}
		p.order = append(p.order, r)
		p.total.Add(1)
		p.receive(r, resp, 0)
		p.done.Add(1)
		if r.err != nil {
			return nil, r.err
		}
		res.main = filesDir + r.name
		res.info.Title = path.Base(p.final.Path)
		return res, nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxPage {
		return nil, errors.New("the page is larger than 64 MB")
	}
	p.bytes.Add(int64(len(body)))
	if isChallenge(resp, body) {
		return nil, errors.New("the site shows a browser check that only a real browser can pass")
	}
	if asked, err := url.Parse(addr); err == nil && loginPath.MatchString(p.final.Path) && !loginPath.MatchString(asked.Path) {
		return nil, errLogin
	}
	if err := os.WriteFile(filepath.Join(p.dir, "page.html"), body, 0o644); err != nil {
		return nil, err
	}

	text := body
	if r, err := charset.NewReader(strings.NewReader(string(body)), resp.Header.Get("Content-Type")); err == nil {
		if b, err := io.ReadAll(r); err == nil {
			text = b
		}
	}
	p.refs, p.css = newRefs(), newRefs()
	p.known, p.order = map[string]*resource{}, nil
	p.done.Store(0)
	p.total.Store(0)
	p.log("page", "read %s of HTML, looking for the files it needs", formatBytes(int64(len(body))))
	w := rewriteHTML(strings.TrimPrefix(string(text), "\ufeff"), p.final, p.opts.htmlOptions, p.refs, p.fetch)
	p.wg.Wait()
	if err := p.ctx.Err(); err != nil {
		// keep what is there, marked as incomplete by the caller
		for _, r := range p.order {
			if r.name == "" && r.err == nil {
				r.err = err
			}
		}
	}

	for _, r := range p.order {
		if r.stylesheet && r.err == nil {
			r.err = p.writeCSS(r)
		}
	}
	if err := os.WriteFile(filepath.Join(p.dir, "index.html"), p.refs.resolve(w.out.String()), 0o644); err != nil {
		return nil, err
	}
	res.info, res.embeds, res.text, res.main = w.info, w.embeds, w.text, "index.html"
	return res, nil
}

var loginPath = regexp.MustCompile(`(?i)(^|/)(log-?in|sign-?in|checkpoint)(/|\.|$)`)

func (p *pageSaver) log(part, format string, args ...any) {
	if p.opts.log != nil {
		p.opts.log(part, format, args...)
	}
}

// fetch starts the download of a file, once per address.
func (p *pageSaver) fetch(addr string, stylesheet bool) *resource {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r, ok := p.known[addr]; ok {
		return r
	}
	r := &resource{url: addr, stylesheet: stylesheet}
	p.known[addr] = r
	p.order = append(p.order, r)
	p.total.Add(1)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.done.Add(1)
		select {
		case p.slots <- struct{}{}:
			defer func() { <-p.slots }()
			p.download(r)
			switch {
			case r.err != nil:
				p.log("page", "failed: %s: %s", logURL(r.url), explain(r.err))
			case r.reused:
				p.log("page", "in the store already: %s, %s", r.name, formatBytes(r.size))
			case r.stylesheet:
				p.log("page", "got the style sheet %s", r.name)
			default:
				p.log("page", "saved %s, %s", r.name, formatBytes(r.size))
			}
		case <-p.ctx.Done():
			r.err = p.ctx.Err()
		}
	}()
	return r
}

func (p *pageSaver) download(r *resource) {
	for try := 0; ; try++ {
		p.downloadOnce(r)
		if !isCutShort(r.err) || try >= min(p.opts.retries, 2) || p.ctx.Err() != nil {
			return
		}
		r.err, r.size = nil, 0
	}
}

func (p *pageSaver) downloadOnce(r *resource) {
	h := p.headers("*/*")
	u, _ := url.Parse(r.url)
	if p.final == nil {
		// not shown on a page
	} else if sameOrigin(u, p.final) {
		ref := *p.final
		ref.Fragment, ref.User = "", nil
		h.Set("Referer", ref.String())
	} else if !p.opts.onion {
		h.Set("Referer", p.final.Scheme+"://"+p.final.Host+"/")
	}

	var old *urlEntry
	if !r.stylesheet && !p.opts.refetch {
		if old = p.store.urlEntry(r.url); old != nil {
			if time.Now().Before(old.Fresh) && p.reuse(r, old) {
				return
			}
			if old.ETag != "" {
				h.Set("If-None-Match", old.ETag)
			}
			if old.Modified != "" {
				h.Set("If-Modified-Since", old.Modified)
			}
		}
	}
	resp, err := get(p.ctx, p.client, r.url, h, min(p.opts.retries, 2))
	if err != nil {
		r.err = err
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		if old == nil || !p.reuse(r, old) {
			r.err = errors.New("the stored copy is missing")
		}
		return
	}
	p.receive(r, resp, p.opts.maxFile)
}

// reuse links a file from an earlier save.
func (p *pageSaver) reuse(r *resource, e *urlEntry) bool {
	u, _ := url.Parse(r.url)
	name := localName(u, extension(u, e.Type))
	dest := filepath.Join(p.dir, filesDir, name)
	if os.MkdirAll(filepath.Dir(dest), 0o755) != nil || !p.store.link(e.SHA256, dest, -1) {
		return false
	}
	r.name, r.sha, r.ctype, r.size, r.reused = name, e.SHA256, e.Type, fileSize(dest), true
	return true
}

// receive stores a response body.
func (p *pageSaver) receive(r *resource, resp *http.Response, limit int64) {
	r.ctype, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
	u, _ := url.Parse(r.url)
	if p.refs != nil && r.ctype == "text/html" {
		r.err = errors.New("the site sent a web page instead of the file")
		return
	}
	if limit > 0 && resp.ContentLength > limit {
		r.err = fmt.Errorf("larger than the %s limit", formatBytes(limit))
		return
	}

	if r.stylesheet {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage))
		if err != nil {
			r.err = err
			return
		}
		p.bytes.Add(int64(len(body)))
		base := resp.Request.URL
		r.css = rewriteCSS(string(body), func(addr string, stylesheet bool) string {
			u := parseRef(base, addr)
			if u == nil {
				return addr
			}
			fragment := ""
			if u.Fragment != "" {
				fragment = "#" + u.EscapedFragment()
				u.Fragment, u.RawFragment = "", ""
			}
			res := p.fetch(u.String(), stylesheet)
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.css.add(pendingRef{res, "", fragment, noFile})
		})
		r.name = localName(u, ".css")
		return
	}

	dir := filepath.Join(p.dir, filesDir)
	if r.err = os.MkdirAll(dir, 0o755); r.err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		r.err = err
		return
	}
	hash := sha256.New()
	body := io.Reader(resp.Body)
	if limit > 0 {
		body = io.LimitReader(body, limit+1)
	}
	r.size, err = io.Copy(io.MultiWriter(tmp, hash, counter{&p.bytes}), body)
	if err1 := tmp.Close(); err == nil {
		err = err1
	}
	if err == nil && limit > 0 && r.size > limit {
		err = fmt.Errorf("larger than the %s limit", formatBytes(limit))
	}
	if err != nil {
		os.Remove(tmp.Name())
		r.err = err
		return
	}
	os.Chmod(tmp.Name(), 0o644)
	r.sha = hex.EncodeToString(hash.Sum(nil))
	name := localName(u, extension(u, r.ctype))
	if r.reused, r.err = p.store.place(tmp.Name(), r.sha, filepath.Join(dir, name)); r.err != nil {
		return
	}
	r.name = name

	cc := strings.ToLower(resp.Header.Get("Cache-Control"))
	if !strings.Contains(cc, "no-store") {
		e := &urlEntry{SHA256: r.sha, Type: r.ctype, ETag: resp.Header.Get("ETag"), Modified: resp.Header.Get("Last-Modified")}
		if i := strings.Index(cc, "max-age="); i >= 0 && !strings.Contains(cc, "no-cache") {
			digits := cc[i+8:]
			if end := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); end >= 0 {
				digits = digits[:end]
			}
			secs, _ := strconv.Atoi(digits)
			e.Fresh = time.Now().Add(time.Duration(min(secs, 30*86400)) * time.Second)
		}
		if e.ETag != "" || e.Modified != "" || !e.Fresh.IsZero() {
			p.store.setURL(r.url, e)
		}
	}
}

func (p *pageSaver) writeCSS(r *resource) error {
	dest := filepath.Join(p.dir, filesDir, r.name)
	if err := writeFile(dest, p.css.resolve(r.css), 0o644); err != nil {
		return err
	}
	var err error
	r.sha, r.size, r.reused, err = p.store.ingest(dest)
	r.css = ""
	return err
}

// avatars downloads the pictures of the posts' authors. Missing ones do not
// matter.
func (p *pageSaver) avatars(posts map[int]*post) {
	p.log("page", "getting profile pictures")
	p.refs = newRefs() // refuses web pages sent instead of a picture
	got := map[string]*resource{}
	for _, o := range posts {
		if got[o.Avatar] == nil && safeLink(o.Avatar) != "" && len(got) < 300 {
			got[o.Avatar] = p.fetch(o.Avatar, false)
		}
	}
	p.wg.Wait()
	for _, o := range posts {
		if r := got[o.Avatar]; r != nil && r.err == nil && r.name != "" {
			o.avatar = filesDir + r.name
		}
	}
}

type counter struct{ n *atomic.Int64 }

func (c counter) Write(b []byte) (int, error) {
	c.n.Add(int64(len(b)))
	return len(b), nil
}

func sameOrigin(a, b *url.URL) bool { return a.Scheme == b.Scheme && a.Host == b.Host }

var typeExt = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp",
	"image/avif": ".avif", "image/svg+xml": ".svg", "image/x-icon": ".ico", "image/vnd.microsoft.icon": ".ico",
	"text/css": ".css", "text/javascript": ".js", "application/javascript": ".js", "application/json": ".json",
	"font/woff2": ".woff2", "font/woff": ".woff", "font/ttf": ".ttf", "font/otf": ".otf",
	"video/mp4": ".mp4", "video/webm": ".webm", "audio/mpeg": ".mp3", "audio/ogg": ".ogg",
	"application/pdf": ".pdf", "application/zip": ".zip", "text/plain": ".txt", "application/xml": ".xml", "text/xml": ".xml",
}

// extension picks a file extension. Images follow their real type, since
// sites often serve WebP under a .jpg address.
func extension(u *url.URL, ctype string) string {
	ext := strings.ToLower(path.Ext(u.Path))
	if len(ext) > 6 || unsafeName.MatchString(ext) {
		ext = ""
	}
	if known, ok := typeExt[ctype]; ok && (ext == "" || strings.HasPrefix(ctype, "image/")) {
		return known
	}
	switch ext {
	case ".php", ".asp", ".aspx", ".cgi", ".html", ".htm":
		ext = ""
	}
	return ext
}

// cleanURL removes a user name and password embedded in an address.
func cleanURL(s string) string {
	if u, err := url.Parse(s); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	return s
}
