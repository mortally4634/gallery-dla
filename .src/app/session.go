package main

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

var (
	// how often a running save looks for newer cookies without being asked
	cookieCheck = 3 * time.Minute
	// the browser is not read more often than this, however many requests fail
	cookieReread = 5 * time.Second
)

type cookieKey struct{ domain, path, name string }

func (c cookie) key() cookieKey {
	return cookieKey{strings.ToLower(strings.TrimPrefix(c.Domain, ".")), c.Path, c.Name}
}

// session keeps the cookies of one save current while it runs. Sites replace
// them now and then, and the browser is where the new ones turn up.
type session struct {
	a    *app
	v    values
	host string
	tor  bool

	mu   sync.Mutex
	from cookieSource
	all  []cookie             // at the start
	own  []cookie             // of the site, as used now
	raw  map[cookieKey]string // what the browser had when last asked
	news []cookie             // everything it has changed since the start
	read time.Time
}

func (a *app) openSession(v values, host string, renew bool) (*session, error) {
	all, from, err := a.loadCookies(v, host, renew)
	if err != nil {
		return nil, err
	}
	s := &session{a: a, v: v, host: host, from: from, raw: map[cookieKey]string{}}
	for _, c := range all {
		s.raw[c.key()] = c.Value
	}
	s.all = a.vault.applyRotated(host, all)
	s.own = siteCookies(s.all, host)
	return s, nil
}

// current returns the site's cookies in use and where they came from.
func (s *session) current() ([]cookie, cookieSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.own, s.from
}

// renew returns what has changed in the browser after the first seen changes,
// and how many there are now.
func (s *session) renew(seen int) ([]cookie, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.news) == seen && time.Since(s.read) >= cookieReread {
		s.reread()
		s.read = time.Now()
	}
	return s.news[seen:], len(s.news)
}

func (s *session) reread() {
	if s.from.browser == "" && s.from.file == "" {
		return
	}
	all, from, err := s.a.loadCookies(s.v, s.host, true)
	if err != nil || from.stored {
		return
	}
	own := siteCookies(all, s.host)
	// the browser may have logged out, but this save does not have to
	loggedOut := loginOf(own, s.host) == "" && loginOf(s.own, s.host) != ""
	now := time.Now().Unix()
	changed := 0
	for _, c := range all {
		mine := site(c.Domain) == site(s.host)
		if mine && loggedOut || !mine && s.tor || c.Value == "" || c.Expires != 0 && c.Expires <= now {
			continue
		}
		if old, ok := s.raw[c.key()]; ok && old == c.Value {
			continue
		}
		s.raw[c.key()] = c.Value
		s.news = append(s.news, c)
		if mine {
			changed++
		}
	}
	if changed > 0 {
		s.own, s.from = own, from
		s.a.ui.log("login", "%s from %s for %s, using them from now on",
			plural(changed, "newer cookie"), firstSet(from.file, from.browser), site(s.host))
	}
}

// watch looks for newer cookies now and then, before the site refuses the old
// ones.
func (s *session) watch(ctx context.Context, check func()) {
	_, from := s.current()
	if from.browser == "" && from.file == "" || asksForPassword(from.browser) {
		return
	}
	tick := time.NewTicker(cookieCheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			check()
		}
	}
}

// asksForPassword tells if reading a browser can open a dialog, as macOS does
// for Chrome and its relatives.
func asksForPassword(browser string) bool {
	name, _, _ := strings.Cut(browser, ":")
	switch name {
	case "", "firefox", "librewolf", "zen", "floorp", "waterfox", "safari":
		return false
	}
	return runtime.GOOS == "darwin"
}

// rotated is a cookie that a site has replaced during a save. The browser
// still has the old value, which may not work any more.
type rotated struct {
	cookie
	Was string `json:"was"`
}

// rotate remembers cookies the site has replaced.
func (s *session) rotate(cookies []cookie) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []rotated
	for _, c := range cookies {
		if was := s.raw[c.key()]; was != "" && was != c.Value && c.Value != "" {
			list = append(list, rotated{c, was})
		}
	}
	if len(list) == 0 {
		return
	}
	// what was replaced before, if that still counts
	byKey := map[cookieKey]bool{}
	for _, r := range list {
		byKey[r.key()] = true
	}
	var old []rotated
	readJSON(s.a.vault.rotatedFile(s.host), &old)
	for _, r := range old {
		if !byKey[r.key()] && s.raw[r.key()] == r.Was {
			list = append(list, r)
		}
	}
	if err := s.a.vault.saveRotated(s.host, list); err != nil {
		s.a.ui.warn("could not write to .credentials: %v", err)
		return
	}
	s.a.ui.log("login", "%s replaced %s, keeping the new ones for next time", site(s.host), plural(len(list), "cookie"))
}

// watchPage notes the cookies a page sets.
func (s *session) watchPage(u *url.URL, set []*http.Cookie) {
	var list []cookie
	for _, c := range set {
		if c.MaxAge < 0 || !c.Expires.IsZero() && c.Expires.Before(time.Now()) {
			continue // removed
		}
		n := cookie{Name: c.Name, Value: c.Value, Domain: firstSet(c.Domain, u.Hostname()), Path: firstSet(c.Path, "/"), Secure: c.Secure}
		if c.Quoted {
			n.Value = `"` + n.Value + `"`
		}
		if c.MaxAge > 0 {
			n.Expires = time.Now().Unix() + int64(c.MaxAge)
		} else if !c.Expires.IsZero() {
			n.Expires = c.Expires.Unix()
		}
		if site(n.Domain) == site(s.host) {
			list = append(list, n)
		}
	}
	s.rotate(list)
}

func (v vault) rotatedFile(host string) string {
	return strings.TrimSuffix(v.cookieFile(host), ".txt") + ".new.json"
}

func (v vault) saveRotated(host string, list []rotated) error {
	if err := v.init(); err != nil {
		return err
	}
	return writeJSON(v.rotatedFile(host), list, 0o600)
}

func (v vault) dropRotated(host string) { os.Remove(v.rotatedFile(host)) }

// applyRotated puts in what the site has replaced during earlier saves. Once
// the browser has other values than it had then, those are the newest.
func (v vault) applyRotated(host string, all []cookie) []cookie {
	var list []rotated
	if readJSON(v.rotatedFile(host), &list) != nil || len(list) == 0 {
		return all
	}
	have := map[cookieKey]int{}
	for i, c := range all {
		have[c.key()] = i
	}
	out := append([]cookie{}, all...)
	now := time.Now().Unix()
	for _, r := range list {
		i, ok := have[r.key()]
		if !ok && len(all) == 0 {
			return all // no cookies wanted
		}
		if !ok || all[i].Value != r.Was {
			v.dropRotated(host)
			return all
		}
		if r.Expires == 0 || r.Expires > now {
			out[i].Value, out[i].Expires = r.Value, r.Expires
		}
	}
	return out
}

// limits makes all downloads of a save wait for a server that wants a pause.
type limits struct {
	mu    sync.Mutex
	until map[string]time.Time
}

type limitKey struct{}
type patienceKey struct{}

// patient sets how long get may wait for a server that limits requests.
func patient(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, patienceKey{}, d)
}

func (l *limits) block(host string, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.until == nil {
		l.until = map[string]time.Time{}
	}
	if t := time.Now().Add(d); t.After(l.until[host]) {
		l.until[host] = t
	}
}

func (l *limits) wait(ctx context.Context, host string) error {
	for {
		l.mu.Lock()
		d := time.Until(l.until[host])
		l.mu.Unlock()
		if d <= 0 {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
}
