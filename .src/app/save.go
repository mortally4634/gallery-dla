package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const version = "1.7.0"

type app struct {
	home  string
	ui    *ui
	eng   engine
	tor   torProcess
	vault vault

	mu      sync.Mutex
	warm    *standby
	warming chan struct{}
	cookies map[string]*cookieLoad
}

type cookieLoad struct {
	done    chan struct{}
	at      time.Time
	cookies []cookie
	err     error
}

// details is written to details.json. Request and response headers are left
// out on purpose: they contain cookies.
type details struct {
	URL      string `json:"url"`
	FinalURL string `json:"final_url,omitempty"`
	SavedAt  string `json:"saved_at"`
	Complete bool   `json:"complete"`
	Mode     string `json:"mode"`
	Open     string `json:"open,omitempty"`
	pageInfo
	HTTPStatus  int    `json:"http_status,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Gallery     string `json:"gallery,omitempty"`
	Tor         bool   `json:"via_tor"`
	Cookies     bool   `json:"used_browser_cookies"`
	Program     string `json:"saved_with"`
	// which posts this save was meant to have, unless it was cut short
	Content map[string]string `json:"content,omitempty"`
	Changes *changes          `json:"changes,omitempty"`
	Files   []fileInfo        `json:"files"`
	Posts   []postRef         `json:"posts,omitempty"`
	Failed  []failInfo        `json:"failed,omitempty"`
	Embeds  []string          `json:"embeds_not_saved,omitempty"`
}

type fileInfo struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	URL    string `json:"url,omitempty"`
	Type   string `json:"type,omitempty"`
	// what was downloaded, if this was made from it
	Originals []original `json:"converted_from,omitempty"`
}

type failInfo struct {
	URL   string `json:"url"`
	Error string `json:"error"`
}

const (
	exitOK = iota
	exitFailed
	exitPartial // saved, but some media is missing
)

// prepare starts an engine in the background, so the next save can use it
// right away.
func (a *app) prepare() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.warm != nil || a.warming != nil {
		return
	}
	ch := make(chan struct{})
	a.warming = ch
	go func() {
		s, err := a.eng.standby()
		a.mu.Lock()
		if err == nil {
			a.warm = s
		}
		a.warming = nil
		a.mu.Unlock()
		close(ch)
	}()
}

func (a *app) takeEngine() (*standby, error) {
	a.mu.Lock()
	ch := a.warming
	a.mu.Unlock()
	if ch != nil {
		<-ch
	}
	a.mu.Lock()
	s := a.warm
	a.warm = nil
	a.mu.Unlock()
	if s != nil {
		return s, nil
	}
	return a.eng.standby()
}

func (a *app) close() {
	a.mu.Lock()
	ch := a.warming
	a.mu.Unlock()
	if ch != nil {
		<-ch
	}
	if a.warm != nil {
		a.warm.discard()
	}
	a.tor.stop()
}

// browserCookies reads a browser's cookies. Unless fresh ones are wanted,
// they can be a few minutes old.
func (a *app) browserCookies(browser string, fresh bool) *cookieLoad {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l := a.cookies[browser]; l != nil {
		loading := true
		select {
		case <-l.done:
			loading = false
		default:
		}
		if loading || !fresh && time.Since(l.at) < 3*time.Minute {
			return l
		}
	}
	l := &cookieLoad{done: make(chan struct{}), at: time.Now()}
	if a.cookies == nil {
		a.cookies = map[string]*cookieLoad{}
	}
	a.cookies[browser] = l
	go func() {
		l.cookies, l.err = a.eng.cookies(browser)
		close(l.done)
	}()
	return l
}

// pickBrowser resolves the browser setting. The result is empty if no
// browser should or can be used.
func (a *app) pickBrowser(v values) string {
	b := v.get("browser")
	switch b {
	case "none":
		return ""
	case "auto":
		name, id := defaultBrowser()
		if name == "" && id != "" {
			a.ui.warn("cookies from your default browser (%s) cannot be read", id)
		}
		return name
	}
	return b
}

// cookieSource tells where the cookies of a save came from.
type cookieSource struct {
	browser string // empty if no browser was asked
	file    string // given by the user
	stored  bool   // from .credentials, because the browser had no login
}

// loadCookies returns all cookies available for a host: from a given file,
// the browser, or else the ones remembered from last time. With renew, only
// what the browser has right now counts.
func (a *app) loadCookies(v values, host string, renew bool) (all []cookie, from cookieSource, err error) {
	if from.file = v.get("cookies"); from.file != "" {
		if all, err = readCookieFile(expandHome(from.file)); err != nil {
			return nil, from, fmt.Errorf("could not read the cookies file: %w", err)
		}
		a.keepCookies(host, siteCookies(all, host))
		return all, from, nil
	}
	if v.get("browser") == "none" {
		return nil, from, nil
	}
	kept := siteCookies(a.vault.loadCookies(host), host)
	browser := a.pickBrowser(v)
	if browser == "" {
		from.stored = true
		return kept, from, nil
	}
	from.browser = browser
	l := a.browserCookies(browser, renew)
	<-l.done
	if l.err == nil && !renew && time.Since(l.at) > 5*time.Second && loginOf(siteCookies(l.cookies, host), host) == "" {
		l = a.browserCookies(browser, true) // logged in since then?
		<-l.done
	}
	if errors.Is(l.err, errNoEngine) {
		from.stored = true
		return kept, from, nil // already mentioned
	}
	if l.err != nil {
		from.stored = true
		if renew {
			// already mentioned
		} else if len(kept) > 0 {
			a.ui.warn("could not read cookies from %s, using the ones in .credentials (%v)", browser, l.err)
		} else {
			a.ui.warn("could not read cookies from %s, continuing logged out (%v)", browser, l.err)
		}
		return kept, from, nil
	}
	own := siteCookies(l.cookies, host)
	if loginOf(own, host) == "" && loginOf(kept, host) != "" {
		// Browsers can be set to forget logins when they close. Keep ours.
		if renew {
			return l.cookies, from, nil
		}
		if findRule(host).login != "" {
			a.ui.info("  %s is not logged in to %s, using the login kept in .credentials", browser, site(host))
		}
		from.stored = true
		for _, c := range l.cookies {
			if site(c.Domain) != site(host) {
				all = append(all, c)
			}
		}
		return append(all, kept...), from, nil
	}
	a.keepCookies(host, own)
	return l.cookies, from, nil
}

func (a *app) keepCookies(host string, own []cookie) {
	if err := a.vault.saveCookies(host, own); err != nil {
		a.ui.warn("could not write to .credentials: %v", err)
	}
}

// newerCookies looks for a better login after a site refused the one in own.
func (a *app) newerCookies(v values, host string, own []cookie, from cookieSource, failed bool) bool {
	if from.browser == "" {
		return false
	}
	all, now, err := a.loadCookies(v, host, true)
	if err != nil || now.stored {
		return false
	}
	login := loginOf(siteCookies(all, host), host)
	if login == "" {
		// without the kept login there may at least be what everyone can see
		return failed && from.stored && loginOf(own, host) != ""
	}
	return login != loginOf(own, host)
}

// describe says where cookies come from, without showing any.
func (from cookieSource) describe(all, own []cookie, host string) string {
	name := site(host)
	where := from.browser
	switch {
	case from.file != "":
		where = from.file
	case from.stored:
		where = ".credentials"
	case where == "":
		return "not using any cookies"
	}
	s := fmt.Sprintf("%s from %s, %d of them for %s", plural(len(all), "cookie"), where, len(own), name)
	if findRule(host).login != "" {
		if loginOf(own, host) != "" {
			return s + ", with a login"
		}
		return s + ", without a login"
	}
	return s
}

// loginHint tells what to do about a site that wants a login.
func loginHint(host string, own []cookie, from cookieSource, account bool) string {
	name := site(host)
	switch {
	case account:
		return fmt.Sprintf("%s refused the login. If your password has changed, run: %s login %s", name, selfCommand(), name)
	case from.file != "":
		return fmt.Sprintf("%s does not accept the cookies in %s. Export them again while logged in.", name, from.file)
	case from.browser == "":
		return fmt.Sprintf("%s wants a login, but there is no browser to take cookies from. Choose one with --browser.", name)
	case loginOf(own, host) != "" && findRule(host).login != "":
		return fmt.Sprintf("%s refused your login, and %s has no newer cookies. Log in to %s again in %s, then save the link again. "+
			"If you are logged in, your account may not be allowed to see this.", name, from.browser, name, from.browser)
	}
	return fmt.Sprintf("%s wants a login, and %s has no newer cookies for it. Log in to %s in %s, then save the link again.",
		name, from.browser, name, from.browser)
}

// What sites and gallery-dl say when a login is missing or has expired.
var reNeedsLogin = regexp.MustCompile(`(?i)AuthRequired|AuthenticationError|AuthorizationError|401 Unauthorized|could not authenticate|` +
	`redirect to login|log.?in required|login_required|cookies? (?:required|needed|set\b|tokens expired)|'login' page|login session|no longer valid|sign in to|use --cookies`)

var reScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// parseLink completes an address typed without https://.
func parseLink(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if link := handleLink(raw); link != "" {
		raw = link
	}
	if !strings.Contains(raw, "://") && (!reScheme.MatchString(raw) || regexp.MustCompile(`^[^/?#]+\.[^/?#]+:\d+`).MatchString(raw) || strings.HasPrefix(raw, "localhost:")) {
		host, _, _ := strings.Cut(raw, "/")
		if h, _, ok := strings.Cut(host, ":"); ok {
			host = h
		}
		if isOnion(host) || host == "localhost" {
			raw = "http://" + raw
		} else {
			raw = "https://" + raw
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%q is not a link", raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() == "" {
		return nil, fmt.Errorf("%q is not a link", raw)
	}
	return u, nil
}

// saveDir creates a new folder for one save.
func saveDir(root string, u *url.URL, now time.Time, flat bool) (string, error) {
	parent := root
	if !flat {
		host, name := pageName(u)
		parent = filepath.Join(root, host, name)
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	stamp := now.Format("2006-01-02_15-04-05")
	for n := 1; ; n++ {
		dir := filepath.Join(parent, stamp)
		if n > 1 {
			dir += fmt.Sprintf("-%d", n)
		}
		if err := os.Mkdir(dir, 0o755); !errors.Is(err, fs.ErrExist) {
			return dir, err
		}
	}
}

// pageName turns a link into folder names. Links to the same page get the
// same ones.
func pageName(u *url.URL) (host, name string) {
	host = strings.Trim(unsafeName.ReplaceAllString(strings.ToLower(u.Host), "_"), ".")
	name = strings.Trim(u.Path, "/")
	if u.Opaque != "" {
		host, name = u.Scheme, u.Opaque
	}
	exact := name + "?" + u.RawQuery
	name = strings.Trim(unsafeName.ReplaceAllString(strings.ReplaceAll(name, "/", "_"), "_"), "._-")
	if name == "" {
		name = "home"
	}
	if u.RawQuery != "" || len(name) > 80 {
		if len(name) > 80 {
			name = name[:80]
		}
		name += "-" + hashString(exact)[:6]
	}
	if host == "" {
		host = "other"
	}
	return host, name
}

// pageKey identifies the page a save is of.
func pageKey(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return link
	}
	host, name := pageName(u)
	return host + "/" + name
}

// folder is where saves go: the current folder unless the user chose one.
// Next to the program itself they get a folder of their own.
func (a *app) folder(v values) string {
	f := expandHome(v.get("folder"))
	if f == "." {
		wd, err := os.Getwd()
		if err != nil || sameFile(wd, a.home) {
			return a.ownFolder()
		}
		return wd
	}
	if !filepath.IsAbs(f) {
		f = filepath.Join(a.home, f)
	}
	return f
}

// flat tells if saves go straight into the folder, without one for the site
// and page: the user has picked the place by going there.
func (a *app) flat(v values) bool {
	return v.get("folder") == "." && a.folder(v) != a.ownFolder()
}

// index updates the list of all saves. Where the user keeps saves in folders
// of their own, it is only made when asked for.
func (a *app) index(v values, root string, st *store) {
	if !a.flat(v) || fileSize(filepath.Join(root, "index.html")) >= 0 {
		writeIndex(root, st) // leaves an index.html of something else alone
	}
}

// ownFolder is the archive next to the program.
func (a *app) ownFolder() string {
	dir := filepath.Join(a.home, "Archive")
	if old := filepath.Join(a.home, "archive"); fileSize(dir) < 0 && fileSize(old) >= 0 {
		return old // from before version 1.2
	}
	return dir
}

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// store returns the store for an archive folder. Folders share the one next
// to the program, so nothing is downloaded twice. Hard links do not work
// across drives, so a folder on another one gets its own.
func (a *app) store(root string) *store {
	own := &store{filepath.Join(root, ".store")}
	if fileSize(own.dir) >= 0 {
		return own
	}
	shared := &store{filepath.Join(a.ownFolder(), ".store")}
	if os.MkdirAll(shared.dir, 0o755) != nil {
		return own
	}
	f, err := os.CreateTemp(shared.dir, ".link-*")
	if err != nil {
		return own
	}
	f.Close()
	defer os.Remove(f.Name())
	test := filepath.Join(root, filepath.Base(f.Name()))
	if os.Link(f.Name(), test) != nil {
		return own
	}
	os.Remove(test)
	return shared
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// media collects the engine's reports.
type media struct {
	mu        sync.Mutex
	active    map[int]int64
	bytes     int64
	files     map[string]*event // by path
	failed    []failInfo
	category  string
	posts     map[int]*post
	logged    map[string]bool
	converted conversion
	none      bool
	login     bool  // the site asked for a login
	denied    bool  // the site answered 403, which can have other reasons
	stopped   int64 // posts already saved before, if that ended the job
	pause     pause
	gaveUp    []string // sites that made us wait for too long
	status    int
	err       error
}

func (m *media) progress() (files int, bytes int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	bytes = m.bytes
	for _, n := range m.active {
		bytes += n
	}
	return len(m.files), bytes
}

// pause is the time until which a site does not want requests.
type pause struct {
	site  string
	until time.Time
}

// save archives one link and returns an exit code.
func (a *app) save(ctx context.Context, raw string, v values, extra []string) int {
	return a.saveLink(ctx, raw, v, extra, false)
}

// saveLink does one try. The second one, with renewed set, is made if the
// browser has newer cookies than those a site refused.
func (a *app) saveLink(ctx context.Context, raw string, v values, extra []string, renewed bool) int {
	start := time.Now()
	u, err := parseLink(raw)
	if err != nil {
		a.ui.fail("%v", err)
		return exitFailed
	}
	mode := v.get("mode")
	web := u.Scheme == "http" || u.Scheme == "https"
	if !web {
		mode = "media" // an address only gallery-dl understands
	}
	host := u.Hostname()
	onion := isOnion(host)
	log := a.ui.log
	log("start", "gallery-dla %s, %s mode, %s", version, mode, logURL(u.String()))
	if set := v.changed(); set != "" {
		log("start", "options: %s", set)
	}
	rule := findRule(host)
	if mode != "page" {
		if err := a.eng.find(); err != nil {
			a.ui.warn("%v, run: %s setup", err, selfCommand())
			if mode == "media" {
				return exitFailed
			}
			mode = "page"
		}
	}

	parent := ctx
	ctx, cancel := context.WithCancel(context.WithValue(withLog(ctx, log), limitKey{}, &limits{}))
	defer cancel()

	var activity atomic.Value
	activity.Store("connecting")
	var ps *pageSaver
	m := &media{active: map[int]int64{}, files: map[string]*event{}, posts: map[int]*post{}, logged: map[string]bool{}}
	var psReady atomic.Bool
	stop := a.ui.watch(func() string {
		if !psReady.Load() {
			return "  " + activity.Load().(string) + "..."
		}
		var parts []string
		var n int64
		if ps != nil && ps.total.Load() > 0 {
			parts = append(parts, fmt.Sprintf("page %d/%d files", ps.done.Load(), ps.total.Load()))
		}
		if ps != nil {
			n += ps.bytes.Load()
		}
		if files, bytes := m.progress(); files > 0 || bytes > 0 {
			parts = append(parts, fmt.Sprintf("media %d files", files))
			n += bytes
		}
		m.mu.Lock()
		p := m.pause
		m.mu.Unlock()
		if time.Now().Before(p.until) {
			parts = append(parts, fmt.Sprintf("waiting for %s until %s", p.site, p.until.Format("15:04:05")))
		}
		secs := time.Since(start).Seconds()
		parts = append(parts, formatBytes(n), formatBytes(int64(float64(n)/secs))+"/s")
		return "  " + strings.Join(parts, " · ")
	})
	stopped := false
	halt := func() {
		if !stopped {
			stopped = true
			stop()
		}
	}
	defer halt()

	// Tor
	useTor := v.get("tor") == "always" || onion
	torAddr := ""
	if onion && v.get("tor") == "never" {
		a.ui.fail("%v, and the tor option is set to never", errOnion)
		return exitFailed
	}
	if useTor {
		torAddr, err = a.tor.ensure(ctx, v.num("tor-port"), func(s string) { activity.Store(s); log("tor", "%s", s) })
		if err != nil {
			a.ui.fail("%s", explain(err))
			return exitFailed
		}
		log("tor", "using Tor at %s, direct connections are blocked", torAddr)
		activity.Store("connecting through Tor")
	}

	// cookies and logins
	sess, err := a.openSession(v, host, renewed)
	if err != nil {
		a.ui.fail("%v", err)
		return exitFailed
	}
	sess.tor = useTor
	all := sess.all
	own, from := sess.current()
	log("login", "%s", from.describe(all, own, host))
	account := a.vault.login(host)
	if name := v["username"]; name != "" {
		account = &login{name, v["password"]}
		if err := a.vault.saveLogin(host, *account); err != nil {
			a.ui.warn("could not remember the login: %v", err)
		}
	}
	if account != nil {
		log("login", "using the user name and password for %s", site(host))
	}
	if useTor {
		all = own // nothing that could tie other accounts to this visit
	}

	now := time.Now()
	root := a.folder(v)
	dir, err := saveDir(root, u, now, a.flat(v))
	if err != nil {
		a.ui.fail("could not create the save folder: %v", err)
		return exitFailed
	}
	st := a.store(root)
	log("folder", "saving to %s", dir)
	log("folder", "files you already have come from %s", st.dir)
	d := &details{
		URL: cleanURL(u.String()), SavedAt: now.Format(time.RFC3339), Mode: mode,
		Tor: useTor, Cookies: len(own) > 0, Program: "gallery-dla " + version,
	}

	opts := netOptions{
		tor: torAddr, proxy: v.get("proxy"), timeout: time.Duration(max(v.num("timeout"), 1)) * time.Second,
		insecure: v.get("check-cert") == "off", threads: v.num("threads"),
	}
	if ip := v.get("ip"); ip != "auto" {
		opts.family = ip
	}
	if useTor {
		opts.timeout *= 3
	}
	transport, err := newTransport(opts)
	if err != nil {
		a.ui.fail("%v", err)
		os.Remove(dir)
		return exitFailed
	}
	agent := v.get("agent")
	if agent == "" || agent == "auto" {
		agent = defaultUA
	}
	patience := time.Duration(v.num("patience")) * time.Minute
	newSaver := func() *pageSaver {
		own, _ := sess.current()
		jar := newJar(own)
		seen := 0
		renew := func() bool {
			var news []cookie
			news, seen = sess.renew(seen)
			news = siteCookies(news, host)
			fillJar(jar, news)
			return len(news) > 0
		}
		transport := cookieTransport{RoundTripper: transport, jar: jar}
		if mode == "page" { // otherwise the engine knows better
			transport.set = sess.watchPage
		}
		return &pageSaver{
			ctx: ctx, client: &http.Client{Transport: transport}, store: st, dir: dir,
			opts: pageOptions{
				htmlOptions: htmlOptions{scripts: v.on("scripts"), linked: v.on("linked")},
				retries:     v.num("retries"), maxFile: parseSize(v.get("page-max")),
				refetch: v.on("refetch"), agent: agent, onion: onion, log: log, renew: renew,
			},
			known: map[string]*resource{}, slots: make(chan struct{}, v.num("threads")),
		}
	}

	var wg sync.WaitGroup
	var page *pageResult
	var pageErr error
	if mode != "media" {
		ps = newSaver()
		if !rule.shell { // there the page is worth less than the posts
			ps.opts.patience = patience
		}
		log("page", "requesting the page, %d files at a time", v.num("threads"))
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rule.page != nil {
				if alt := rule.page(u); alt != nil {
					page, _ = ps.save(alt.String())
				}
			}
			if page == nil && ctx.Err() == nil {
				page, pageErr = ps.save(u.String())
			}
			if errors.Is(pageErr, errOnion) {
				cancel()
			}
		}()
	}
	if mode != "page" {
		threads := v.num("media-threads")
		if threads == 0 {
			if threads = rule.threads; threads == 0 {
				threads = 4
			}
		}
		if useTor {
			threads = min(threads, 4)
		}
		job := &mediaJob{
			URL: u.String(), Dir: filepath.Join(dir, mediaDir), Args: append(append([]string{}, v.engineArgs()...), extra...),
			Threads: threads, Replies: v.on("replies"), JS: jsRuntime(), Store: st.dir, Refetch: v.on("refetch"),
			Tor: useTor, Login: account, Cache: filepath.Join(a.vault.dir, "cache.sqlite3"),
			Feed: map[string]string{}, StopAfter: v.num("stop-after"), Patience: int(patience.Seconds()),
			Site: site(host), LoginCookie: rule.login, CanRenew: account == nil && (from.browser != "" || from.file != ""),
		}
		if v.get("names") == "original" {
			job.Names = "original"
		}
		job.Animations = v.get("ugoira") == "mkv" && v.get("lossless") != "off" && hasFFmpeg()
		if v.on("metadata") {
			job.Metadata = filepath.Join(dir, metaDir)
		}
		for _, key := range []string{"text-posts", "reposts", "own-replies", "quoted"} {
			job.Feed[key] = v.get(key)
			if _, ok := v[key]; ok {
				job.Given = append(job.Given, key)
			}
		}
		if v.get("browser") != "none" || v["cookies"] != "" {
			job.Cookies = append([]cookie{}, all...)
		}
		if v.get("video") == "on" || v.get("video") == "auto" && rule.video {
			job.Args = append(job.Args, "-o", "extractor.ytdl.enabled=true")
		}
		if rng := firstSet(v["posts"], v["range"]); hostIs(host, "tiktok.com") && reNum.MatchString(rangeEnd(rng)) {
			// gallery-dl would list the whole profile before counting
			job.Args = append(job.Args, "-o", "extractor.tiktok.tiktok-range=1-"+rangeEnd(rng))
		}
		if useTor {
			job.Proxy = "socks5h://" + isolation() + ":x@" + torAddr
		}
		if mode == "full" {
			job.Ignore = []string{"directlink"} // the page saver keeps these
		}
		for _, arg := range extra {
			if strings.HasPrefix(arg, "--download-archive") {
				job.UserArchive = true
			}
		}
		a.vault.init()
		log("media", "asking gallery-dl, %d downloads at a time", threads)
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := a.takeEngine()
			if err != nil {
				m.err = err
				return
			}
			log("media", "gallery-dl is running")
			var mu sync.Mutex
			seen := 0
			update := func(id int) {
				mu.Lock()
				defer mu.Unlock()
				var news []cookie
				if news, seen = sess.renew(seen); id != 0 || len(news) > 0 {
					s.send(newCookies{id, news}) // fails if the engine is done
				}
			}
			watching, done := context.WithCancel(ctx)
			defer done()
			if job.CanRenew {
				go sess.watch(watching, func() { update(0) })
			}
			m.err = s.run(ctx, job, func(ev *event) {
				switch ev.Type {
				case "refused":
					log("login", "%s was refused, looking for newer cookies", logURL(ev.URL))
					go update(ev.ID)
				case "rotated":
					sess.rotate(ev.Cookies)
				default:
					a.mediaEvent(m, ev, v)
				}
			})
		}()
	}
	psReady.Store(true)
	wg.Wait()

	if errors.Is(pageErr, errOnion) && !useTor && v.get("tor") != "never" {
		halt()
		os.RemoveAll(dir)
		removeEmpty(filepath.Dir(dir), root)
		a.ui.info("  the site redirects to a .onion address, switching to Tor")
		v = v.clone()
		v["tor"] = "always"
		return a.saveLink(parent, raw, v, extra, renewed)
	}

	interrupted := ctx.Err() != nil
	if v.get("text-posts") == "off" {
		m.dropTextPosts()
	}
	var av *pageSaver
	if len(m.posts) > 0 && !interrupted {
		av = newSaver()
		av.opts.retries = 0
		av.avatars(m.posts)
	}
	if m.stopped == 0 {
		d.Content = contentOptions(v, extra)
	}
	code := a.finish(ctx, d, v.get("lossless"), root, dir, st, ps, av, page, pageErr, m, interrupted, rule.shell, v.view())
	own, from = sess.current()
	wantsLogin := !interrupted && (m.login || m.status&16 != 0 || m.denied && rule.login != "" || errors.Is(pageErr, errLogin))
	if code == exitOK && loginOf(own, host) != "" {
		wantsLogin = false // it only mentioned cookies
	}
	if wantsLogin {
		a.vault.dropRotated(host) // did not work
	}
	if wantsLogin && !renewed && account == nil && a.newerCookies(v, host, own, from, code == exitFailed) {
		halt()
		if from.stored {
			a.ui.info("  %s refused the kept login, trying again with the cookies %s has now", site(host), from.browser)
		} else {
			a.ui.info("  %s wants a login, and %s has newer cookies. Trying again with those.", site(host), from.browser)
		}
		if code == exitFailed { // it left no folder, and the next try may use the same name
			return a.saveLink(parent, raw, v, extra, true)
		}
		// what was downloaded is in the store by now, so nothing is lost
		file := filepath.Join(dir, "details.json")
		os.Rename(file, file+".old") // the next try must not compare itself with this one
		again := a.saveLink(parent, raw, v, extra, true)
		if again == exitOK {
			os.RemoveAll(dir)
			return again
		}
		os.Rename(file+".old", file)
		a.index(v, root, st)
		if again == exitFailed {
			a.ui.info("  the first try is kept in %s", a.shortPath(dir))
			return code
		}
		return again
	}
	if code != exitFailed {
		a.index(v, root, st)
	}
	halt()
	a.report(d, dir, ps, page, pageErr, m, code, interrupted, rule.shell && !wantsLogin, time.Since(start), v)
	if wantsLogin && code != exitOK {
		a.ui.warn("%s", loginHint(host, own, from, account != nil))
	}
	if len(m.gaveUp) > 0 && code != exitOK && !interrupted {
		a.ui.warn("%s did not take more requests for now. Save the link again later to get the rest. "+
			"Files you already have are not downloaded again.", strings.Join(m.gaveUp, ", "))
	}
	return code
}

func firstSet(list ...string) string {
	for _, s := range list {
		if s != "" {
			return s
		}
	}
	return ""
}

// rangeEnd returns the last number of a range like 1-5 or 2,4,9. It is not a
// plain number if the range is open.
func rangeEnd(s string) string {
	if strings.ContainsAny(s, ":, ") || strings.HasPrefix(s, "-") {
		return ""
	}
	return s[strings.LastIndexByte(s, '-')+1:]
}

func (a *app) mediaEvent(m *media, ev *event, v values) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ev.Path = shortWindowsPath(ev.Path)
	switch ev.Type {
	case "extractor":
		m.category = ev.Category
		a.ui.log("media", "gallery-dl knows this as %s %s", ev.Category, ev.Subcategory)
	case "none":
		m.none = true
		a.ui.log("media", "gallery-dl has nothing for this link")
	case "start":
		a.ui.log("media", "downloading %s from %s", filepath.Base(ev.Path), logURL(ev.URL))
	case "skip":
		delete(m.active, ev.ID)
		a.ui.log("media", "skipped %s", filepath.Base(ev.Path))
	case "post":
		if ev.Post != nil {
			ev.Post.id, ev.Post.data = ev.ID, ev.Data
			m.posts[ev.ID] = ev.Post
			what := squeeze(firstSet(ev.Post.Title, plainText(ev.Post.Text), "no text"))
			a.ui.log("post", "%d: %s", ev.ID, strings.Join(strings.Fields(ev.Post.Date+" "+ev.Post.Author+": "+shorten(what, 80)), " "))
		}
	case "progress":
		m.active[ev.ID] = ev.N
	case "file":
		delete(m.active, ev.ID)
		m.files[ev.Path] = ev
		if !ev.Linked {
			m.bytes += ev.Size
			a.ui.log("media", "saved %s, %s", filepath.Base(ev.Path), formatBytes(ev.Size))
		} else {
			a.ui.log("media", "in the store already: %s, %s", filepath.Base(ev.Path), formatBytes(ev.Size))
		}
	case "fail":
		delete(m.active, ev.ID)
		a.ui.log("media", "failed: %s", logURL(ev.URL))
		m.failed = append(m.failed, failInfo{cleanURL(ev.URL), "download failed"})
		if p := m.posts[ev.PostID]; p != nil {
			p.failed = true
		}
	case "wait":
		until := time.Now().Add(time.Duration(ev.N) * time.Second)
		if until.After(m.pause.until) {
			m.pause = pause{ev.URL, until}
		}
		line := fmt.Sprintf("%s: %s, waiting %d seconds until %s", ev.URL, ev.Msg, ev.N, until.Format("15:04:05"))
		if ev.N >= 30 && !a.ui.verbose {
			a.ui.info("  %s", line)
		} else {
			a.ui.log("wait", "%s", line)
		}
	case "gaveup":
		if !contains(m.gaveUp, ev.URL) {
			m.gaveUp = append(m.gaveUp, ev.URL)
		}
		a.ui.log("wait", "%s wants %d more seconds, which is longer than --patience allows", ev.URL, ev.N)
	case "stopped":
		m.stopped = ev.N
		a.ui.log("media", "stopping, the last %s were saved before", plural(int(ev.N), "post"))
	case "log":
		if m.logged[ev.Msg] {
			return
		}
		m.logged[ev.Msg] = true
		m.login = m.login || reNeedsLogin.MatchString(ev.Msg)
		m.denied = m.denied || strings.Contains(ev.Msg, "[error] 403 Forbidden") || strings.Contains(ev.Msg, "HttpError: '403 Forbidden")
		if strings.Contains(ev.Msg, "[error]") || v.get("output") != "quiet" && strings.Contains(ev.Msg, "[warning]") {
			a.ui.warn("%s", shorten(ev.Msg, 220))
		} else {
			a.ui.log("gallery", "%s", shorten(ev.Msg, 500))
		}
	case "done":
		m.status = ev.Status
		a.ui.log("media", "gallery-dl is done: %s, %s, %d failed", plural(len(m.posts), "post"), plural(len(m.files), "file"), len(m.failed))
	}
}

// shortWindowsPath undoes the form gallery-dl uses for long Windows paths.
func shortWindowsPath(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(p, `\\?\`)
}

// dropTextPosts removes posts that have no media.
func (m *media) dropTextPosts() {
	keep := map[int]bool{}
	for _, ev := range m.files {
		keep[ev.PostID] = true
	}
	for id, p := range m.posts {
		if !keep[id] && !p.failed {
			delete(m.posts, id)
		}
	}
}

// finish records and deduplicates everything that was downloaded.
func (a *app) finish(ctx context.Context, d *details, lossless, top, dir string, st *store, ps, av *pageSaver, page *pageResult,
	pageErr error, m *media, interrupted, shell bool, look view) int {

	if page != nil {
		d.FinalURL, d.HTTPStatus, d.ContentType = page.final, page.status, page.ctype
		d.pageInfo, d.Embeds, d.Open = page.info, page.embeds, page.main
		for _, name := range []string{"index.html", "page.html"} {
			if sha, size, err := hashFile(filepath.Join(dir, name)); err == nil {
				d.Files = append(d.Files, fileInfo{Path: name, Size: size, SHA256: sha, Type: "text/html"})
			}
		}
	} else if ps != nil {
		os.Remove(filepath.Join(dir, "page.html"))
		if pageErr != nil {
			d.Failed = append(d.Failed, failInfo{d.URL, explain(pageErr)})
		}
	}
	if ps != nil {
		for _, r := range ps.order {
			if r.err != nil {
				d.Failed = append(d.Failed, failInfo{cleanURL(r.url), explain(r.err)})
			} else if r.name != "" {
				d.Files = append(d.Files, fileInfo{Path: filesDir + r.name, Size: r.size, SHA256: r.sha, URL: cleanURL(r.url), Type: r.ctype})
			}
		}
	}

	if av != nil {
		have := map[string]bool{}
		for _, f := range d.Files {
			have[f.Path] = true
		}
		for _, r := range av.order {
			if r.err == nil && r.name != "" && !have[filesDir+r.name] {
				d.Files = append(d.Files, fileInfo{Path: filesDir + r.name, Size: r.size, SHA256: r.sha, URL: cleanURL(r.url), Type: r.ctype})
			}
		}
	}

	// media: everything in the folder, including files from postprocessors
	root := filepath.Join(dir, mediaDir)
	if n := m.dropHalves(); n > 0 && !interrupted {
		a.ui.warn("%s left out, because only a part could be saved. The rest may be larger than max-size.", plural(n, "video"))
	}
	moveSidecars(root, filepath.Join(dir, metaDir), m.files)
	var paths []string
	filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return nil
		}
		if strings.HasSuffix(p, ".part") {
			os.Remove(p)
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if len(paths) > 0 {
		a.ui.log("check", "calculating checksums of %s", plural(len(paths), "media file"))
	}
	infos := make([]fileInfo, len(paths))
	parallel(len(paths), func(i int) {
		sha, size, _, err := st.ingest(paths[i])
		if err != nil {
			return
		}
		rel, _ := filepath.Rel(dir, paths[i])
		infos[i] = fileInfo{Path: filepath.ToSlash(rel), Size: size, SHA256: sha}
		if ev := m.files[paths[i]]; ev != nil {
			infos[i].URL = cleanURL(strings.TrimPrefix(ev.URL, "ytdl:"))
			if ev.Key != "" {
				st.setMedia(ev.Key, sha)
			}
		}
	})
	paths, infos = a.lossless(ctx, dir, lossless, st, m, paths, infos)
	gotMedia := len(m.posts) > 0
	for _, fi := range infos {
		if fi.SHA256 != "" {
			gotMedia = true
			d.Files = append(d.Files, fi)
		}
	}
	for _, f := range metadataFiles(dir) {
		d.addFile(dir, f)
	}
	d.Failed = append(d.Failed, m.failed...)
	if !m.none {
		d.Gallery = m.category
	}

	mediaFailed := m.err != nil || m.status != 0
	// where the posts were saved, the page itself is only a bonus
	d.Complete = !interrupted && (ps == nil || page != nil || gotMedia) && !mediaFailed
	if page == nil && !gotMedia {
		os.RemoveAll(dir)
		removeEmpty(filepath.Dir(dir), top)
		return exitFailed
	}
	if len(m.posts) > 0 {
		a.ui.log("write", "writing Posts/ and a page with %s", plural(len(m.posts), "post"))
	}
	a.showPosts(d, dir, page, m, infos, paths, shell, look)
	a.ui.log("write", "writing details.json, %s", plural(len(d.Files), "file"))
	if err := writeJSON(filepath.Join(dir, "details.json"), d, 0o644); err != nil {
		a.ui.fail("could not write details.json: %v", err)
		return exitPartial
	}
	if !d.Complete {
		return exitPartial
	}
	return exitOK
}

// showPosts adds a readable view of a gallery's posts. It becomes the main
// page where the site's own page has nothing to show without scripts.
func (a *app) showPosts(d *details, dir string, page *pageResult, m *media, infos []fileInfo, paths []string, shell bool, look view) {
	if len(m.posts) == 0 {
		return
	}
	var posts []*post
	for i := range infos {
		if ev := m.files[paths[i]]; ev != nil && infos[i].SHA256 != "" {
			if p := m.posts[ev.PostID]; p != nil {
				p.files = append(p.files, infos[i].Path)
			}
		}
	}
	for _, p := range m.posts {
		posts = append(posts, p)
	}
	sort.Slice(posts, func(i, j int) bool { return posts[i].id < posts[j].id })
	for _, p := range posts {
		sort.Slice(p.files, func(i, j int) bool {
			return m.files[filepath.Join(dir, filepath.FromSlash(p.files[i]))].ID < m.files[filepath.Join(dir, filepath.FromSlash(p.files[j]))].ID
		})
	}

	d.Posts = postRefs(posts)
	d.Changes = compareSaves(dir, d)

	first := posts[0]
	empty := page == nil || page.text < 400 && strings.HasSuffix(page.main, ".html")
	name := "posts.html"
	if shell || empty {
		if page != nil && page.main == "index.html" {
			if os.Rename(filepath.Join(dir, "index.html"), filepath.Join(dir, "site.html")) == nil {
				for i := range d.Files {
					if d.Files[i].Path == "index.html" {
						d.Files[i].Path = "site.html"
					}
				}
			}
		}
		name = "index.html"
		d.Open = name
		if p := feedOwner(posts); p != nil && !mentions(d.Title, p) {
			d.Title, d.Author = p.name(), p.Author
		} else if len(posts) == 1 || d.Title == "" {
			// a shell's title is usually only the site's name
			if d.Title = squeeze(first.Title); d.Title == "" {
				d.Title = shorten(squeeze(plainText(first.Text)), 100)
			}
		}
	}
	for dst, s := range map[*string]string{&d.Title: first.Title, &d.Author: first.Author, &d.Published: first.Date, &d.Description: plainText(first.Text)} {
		if *dst == "" {
			*dst = shorten(squeeze(s), 300)
		}
	}
	made, err := writePosts(dir, name, d, posts, look)
	if err != nil {
		a.ui.warn("could not write all posts: %v", err)
	}
	for _, name := range made {
		d.addFile(dir, name)
	}
}

// addFile lists a file this program has made.
func (d *details) addFile(dir, name string) {
	if sha, size, err := hashFile(filepath.Join(dir, filepath.FromSlash(name))); err == nil {
		d.Files = append(d.Files, fileInfo{Path: name, Size: size, SHA256: sha})
	}
}

// moveSidecars moves the .json and .txt files that gallery-dl's own options
// write next to the media. Files that were downloaded stay.
func moveSidecars(media, meta string, downloaded map[string]*event) {
	filepath.WalkDir(media, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() || downloaded[p] != nil {
			return nil
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".json", ".jsonl", ".txt":
			if rel, err := filepath.Rel(media, p); err == nil {
				dest := filepath.Join(meta, rel)
				if os.MkdirAll(filepath.Dir(dest), 0o755) == nil {
					os.Rename(p, dest)
				}
			}
		}
		return nil
	})
	removeEmptyDirs(media)
}

// removeEmptyDirs deletes folders without any file in them, dir included.
func removeEmptyDirs(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			removeEmptyDirs(filepath.Join(dir, e.Name()))
		}
	}
	os.Remove(dir) // fails unless it is empty
}

// metadataFiles lists the metadata folder and removes what was cut short.
func metadataFiles(dir string) (out []string) {
	filepath.WalkDir(filepath.Join(dir, metaDir), func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return nil
		}
		if strings.HasSuffix(p, ".part") {
			os.Remove(p)
		} else if rel, err := filepath.Rel(dir, p); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return
}

// dropHalves removes videos of which yt-dlp only saved the sound or only the
// picture. It does that when the other one is larger than max-size.
func (m *media) dropHalves() (n int) {
	for p, ev := range m.files {
		if !strings.HasPrefix(ev.URL, "ytdl:") || fileSize(p) >= 0 {
			continue
		}
		halves, _ := filepath.Glob(globEscape(strings.TrimSuffix(p, filepath.Ext(p))) + ".f*")
		for _, half := range halves {
			if m.files[half] == nil {
				os.Remove(half)
			}
		}
		delete(m.files, p)
		m.failed = append(m.failed, failInfo{cleanURL(strings.TrimPrefix(ev.URL, "ytdl:")), "only a part of this video could be saved"})
		m.status |= exitPartial
		n++
	}
	return
}

// feedOwner returns a post by the account that wrote most of a feed. The rest
// are quotes, reposts and replies.
func feedOwner(posts []*post) *post {
	if len(posts) < 2 {
		return nil
	}
	count := map[string]int{}
	for _, p := range posts {
		who := p.Author + "\n" + p.Handle
		if count[who]++; p.Author != "" && count[who]*2 > len(posts) {
			return p
		}
	}
	return nil
}

func (p *post) name() string {
	if p.Handle == "" || p.Handle == p.Author {
		return p.Author
	}
	return fmt.Sprintf("%s (@%s)", p.Author, p.Handle)
}

// mentions reports whether a page's title already names a post's author.
func mentions(title string, p *post) bool {
	title = strings.ToLower(title)
	return strings.Contains(title, strings.ToLower(p.Author)) ||
		p.Handle != "" && strings.Contains(title, strings.ToLower(p.Handle))
}

func (a *app) report(d *details, dir string, ps *pageSaver, page *pageResult, pageErr error,
	m *media, code int, interrupted, shell bool, took time.Duration, v values) {

	u := a.ui
	if pageErr != nil && !interrupted {
		if code != exitFailed {
			u.info("%s", u.dim("  the page itself was not saved: "+explain(pageErr)))
		} else {
			u.fail("page: %s", explain(pageErr))
		}
	}
	if shell && page != nil && page.text < 400 && len(m.posts) == 0 && !interrupted {
		u.warn("this site hides its content from logged out visitors, so the saved page is mostly empty. Log in with your browser and try again.")
	}
	if m.err != nil && !interrupted {
		u.fail("media: %v", m.err)
	}
	if ps == nil && m.none {
		u.fail("gallery-dl does not know this site. Use the full or page mode to save the page itself.")
	}
	if code == exitFailed {
		if interrupted {
			u.fail("stopped, nothing was saved")
		} else if pageErr == nil && m.err == nil && !m.none {
			u.fail("no media found")
		}
		return
	}

	if d.Title != "" {
		line := "  " + u.bold(printable(shorten(d.Title, 80)))
		if d.Author != "" && !strings.HasPrefix(d.Title, d.Author) {
			line += u.dim(" by " + printable(shorten(d.Author, 40)))
		}
		u.info("%s", line)
	}
	if page != nil {
		n, missing := 0, 0
		var size, reused int64
		for _, f := range d.Files {
			if f.Path == "page.html" {
				n, size = 1, f.Size
			}
		}
		for _, r := range ps.order {
			if r.err != nil {
				missing++
			} else {
				n++
				size += r.size
				if r.reused {
					reused += r.size
				}
			}
		}
		line := fmt.Sprintf("  page    %s, %s", plural(n, "file"), formatBytes(size))
		if reused > 0 {
			line += u.dim(fmt.Sprintf(" (%s already stored)", formatBytes(reused)))
		}
		if missing > 0 {
			line += u.yellow(fmt.Sprintf(", %d could not be loaded", missing))
		}
		u.info("%s", line)
	}
	if len(m.files) > 0 || len(m.failed) > 0 {
		var size, reused int64
		for _, ev := range m.files {
			size += ev.Size
			if ev.Linked {
				reused += ev.Size
			}
		}
		line := fmt.Sprintf("  media   %s, %s from %s", plural(len(m.files), "file"), formatBytes(size), m.category)
		if reused > 0 {
			line += u.dim(fmt.Sprintf(" (%s already stored)", formatBytes(reused)))
		}
		if len(m.failed) > 0 {
			line += u.yellow(fmt.Sprintf(", %d failed", len(m.failed)))
		}
		u.info("%s", line)
	}
	if s := m.converted.String(); s != "" {
		u.info("  quality %s", s)
	}
	if m.stopped > 0 {
		u.info("%s", u.dim(fmt.Sprintf("  stopped early: the last %s were already saved before", plural(int(m.stopped), "post"))))
	}
	if len(m.posts) > 0 && strings.HasPrefix(d.Open, "index") {
		line := fmt.Sprintf("  posts   %d", len(m.posts))
		if d.Changes != nil {
			line += ", " + strings.ToLower(d.Changes.String()[:1]) + d.Changes.String()[1:]
		}
		u.info("%s", line)
	}
	word := u.green("saved")
	if interrupted {
		word = u.yellow("stopped, partly saved")
	} else if code == exitPartial {
		word = u.yellow("partly saved")
	}
	u.print(fmt.Sprintf("  %s   %s %s", word, a.shortPath(dir), u.dim(fmt.Sprintf("(%.1fs)", took.Seconds()))))
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// shortPath shows a path relative to the current folder when possible.
func (a *app) shortPath(p string) string {
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, p); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return p
}

// removeEmpty deletes dir and the folders above it while they are empty, but
// never root or anything outside of it.
func removeEmpty(dir, root string) {
	for {
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == "." || !filepath.IsLocal(rel) || os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

func parallel(n int, f func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < min(n, runtime.NumCPU()); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				f(i)
			}
		}()
	}
	wg.Wait()
}

// findSaves lists all saves below dir, newest first.
func findSaves(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() && p != dir {
			rel, _ := filepath.Rel(dir, p)
			if strings.HasPrefix(e.Name(), ".") || strings.Count(rel, string(filepath.Separator)) >= 5 {
				return fs.SkipDir // no saves there, and dir can be anything
			}
		}
		if err == nil && e.Name() == "details.json" {
			out = append(out, filepath.Dir(p))
			return fs.SkipDir
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return filepath.Base(out[i]) > filepath.Base(out[j]) })
	return out
}

// verify compares saves with their checksums.
func (a *app) verify(dir string) int {
	saves := findSaves(dir)
	if len(saves) == 0 {
		a.ui.fail("no saves in %s", dir)
		return exitFailed
	}
	var files, bad atomic.Int64
	for _, s := range saves {
		var d details
		if err := readJSON(filepath.Join(s, "details.json"), &d); err != nil {
			a.ui.fail("%s: %v", a.shortPath(filepath.Join(s, "details.json")), err)
			bad.Add(1)
			continue
		}
		parallel(len(d.Files), func(i int) {
			f := d.Files[i]
			files.Add(1)
			p := filepath.Join(s, filepath.FromSlash(f.Path))
			sha, _, err := hashFile(p)
			if err != nil {
				bad.Add(1)
				a.ui.fail("missing: %s", a.shortPath(p))
			} else if sha != f.SHA256 {
				bad.Add(1)
				a.ui.fail("changed: %s", a.shortPath(p))
			}
		})
	}
	if bad.Load() > 0 {
		a.ui.print(fmt.Sprintf("  %d of %s in %s are damaged", bad.Load(), plural(int(files.Load()), "file"), plural(len(saves), "save")))
		return exitFailed
	}
	a.ui.print(fmt.Sprintf("  %s %s in %s match their checksums", a.ui.green("ok"), plural(int(files.Load()), "file"), plural(len(saves), "save")))
	return exitOK
}
