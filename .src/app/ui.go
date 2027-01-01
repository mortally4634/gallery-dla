package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// ui prints results to stdout and a live status line to stderr.
type ui struct {
	mu    sync.Mutex
	color bool
	live  bool // stderr is a terminal
	quiet bool
	// verbose prints a line for every step
	verbose bool
	status  string
	shown   bool
}

func newUI() *ui {
	tty := term.IsTerminal(int(os.Stderr.Fd()))
	return &ui{
		live:  tty && os.Getenv("TERM") != "dumb",
		color: tty && term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("NO_COLOR") == "" && enableANSI(),
	}
}

func (u *ui) paint(code, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (u *ui) dim(s string) string    { return u.paint("2", s) }
func (u *ui) bold(s string) string   { return u.paint("1", s) }
func (u *ui) green(s string) string  { return u.paint("32", s) }
func (u *ui) yellow(s string) string { return u.paint("33", s) }
func (u *ui) red(s string) string    { return u.paint("31", s) }

func (u *ui) clear() {
	if u.shown {
		fmt.Fprint(os.Stderr, "\r\x1b[K")
		u.shown = false
	}
}

func (u *ui) print(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	fmt.Fprintln(os.Stdout, s)
}

// info is skipped in quiet mode.
func (u *ui) info(format string, args ...any) {
	if !u.quiet {
		u.print(fmt.Sprintf(format, args...))
	}
}

// level applies the output option.
func (u *ui) level(output string) {
	u.quiet = output == "quiet"
	u.verbose = output == "verbose" || output == "debug"
}

// log tells what is being done, in verbose mode. Never pass it a cookie, a
// password or the query of an address.
func (u *ui) log(part, format string, args ...any) {
	if !u.verbose {
		return
	}
	msg := strings.ReplaceAll(printable(fmt.Sprintf(format, args...)), "\n", " ")
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	fmt.Fprintln(os.Stderr, u.dim(fmt.Sprintf("  %s %-8s ", time.Now().Format("15:04:05"), part))+msg)
}

// logURL shortens an address and leaves out its query, which can hold keys.
func logURL(s string) string {
	s = strings.TrimPrefix(cleanURL(s), "ytdl:")
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i] + "?…"
	}
	return shorten(s, 160)
}

func (u *ui) warn(format string, args ...any) { u.complain(u.yellow("! "), format, args) }
func (u *ui) fail(format string, args ...any) { u.complain(u.red("x "), format, args) }

func (u *ui) complain(mark, format string, args []any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	fmt.Fprintln(os.Stderr, "  "+mark+printable(fmt.Sprintf(format, args...)))
}

// watch redraws the status line until the returned function is called.
func (u *ui) watch(text func() string) (stop func()) {
	if !u.live || u.quiet {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				u.mu.Lock()
				u.clear()
				u.mu.Unlock()
				return
			case <-tick.C:
				s := text()
				width, _, err := term.GetSize(int(os.Stderr.Fd()))
				if err != nil || width < 10 {
					width = 80
				}
				if utf8.RuneCountInString(s) >= width {
					s = string([]rune(s)[:width-1])
				}
				u.mu.Lock()
				fmt.Fprint(os.Stderr, "\r\x1b[K"+u.dim(s))
				u.shown = true
				u.mu.Unlock()
			}
		}
	}()
	return func() { close(done); wg.Wait() }
}

// printable removes control characters, so a page title cannot send escape
// sequences to the terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' || r >= 0x7f && r < 0xa0 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 {
			return -1
		}
		return r
	}, s)
}
