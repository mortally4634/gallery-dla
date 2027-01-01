package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/term"
)

// console reads lines, with editing and history on a real terminal.
type console struct {
	term  *term.Terminal
	lines *bufio.Reader
}

func interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func newConsole() *console {
	if interactive() {
		t := term.NewTerminal(struct {
			io.Reader
			io.Writer
		}{os.Stdin, os.Stdout}, "")
		t.AutoCompleteCallback = complete
		return &console{term: t}
	}
	return &console{lines: bufio.NewReader(os.Stdin)}
}

func (c *console) read(prompt string, hidden bool) (string, error) {
	if c.term == nil {
		fmt.Print(prompt)
		line, err := c.lines.ReadString('\n')
		fmt.Println()
		if line != "" {
			err = nil
		}
		return strings.TrimSpace(line), err
	}
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, state)
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		c.term.SetSize(w, h)
	}
	var line string
	if hidden {
		line, err = c.term.ReadPassword(prompt)
	} else {
		c.term.SetPrompt(prompt)
		line, err = c.term.ReadLine()
	}
	if err == term.ErrPasteIndicator {
		err = nil
	}
	return strings.TrimSpace(line), err
}

var commands = []string{"options", "set", "reset", "login", "list", "open", "verify", "prune", "setup", "help", "quit"}

func complete(line string, pos int, key rune) (string, int, bool) {
	if key != '\t' || pos != len(line) || line == "" {
		return "", 0, false
	}
	start := strings.LastIndexByte(line, ' ') + 1
	word := line[start:]
	var words []string
	if start == 0 {
		words = append(words, commands...)
	}
	for _, s := range settings {
		words = append(words, s.key)
	}
	for _, w := range words {
		if word != "" && strings.HasPrefix(w, word) {
			line = line[:start] + w + " "
			return line, len(line), true
		}
	}
	return "", 0, false
}

func (a *app) settingsFile() string { return filepath.Join(a.vault.dir, "settings.json") }

func (a *app) loadSettings() values {
	saved, v := values{}, values{}
	if err := readJSON(a.settingsFile(), &saved); err != nil && !os.IsNotExist(err) {
		a.ui.warn("your saved options could not be read: %v", err)
	}
	for key, val := range saved {
		v.set(key, val) // ignores options that no longer exist
	}
	return v
}

func (a *app) storeSettings(v values) {
	err := a.vault.init()
	if err == nil {
		err = writeJSON(a.settingsFile(), v, 0o600)
	}
	if err != nil {
		a.ui.warn("could not remember the options: %v", err)
	}
}

// prompt is the interactive mode.
func (a *app) prompt() int {
	c := newConsole()
	v := a.loadSettings()
	u := a.ui
	if interactive() {
		a.setup(c, false, false)
	} else {
		a.setup(nil, false, false)
	}
	a.prepare()

	browser := v.get("browser")
	if browser == "auto" {
		if browser, _ = defaultBrowser(); browser == "" {
			browser = "none"
		}
	}
	if browser != "none" && v["cookies"] == "" {
		a.browserCookies(browser) // ready by the time a link is typed
	}
	u.print(u.bold("gallery-dla") + u.dim(fmt.Sprintf("  saves to %s, cookies from %s", a.shortPath(a.folder(v)), browser)))
	u.print(u.dim("Paste one or more links. Other commands: options, login, list, open, help, quit"))

	code := exitOK
	last := ""
	for {
		line, err := c.read("url: ", false)
		if err != nil {
			if err != io.EOF {
				u.fail("%v", err)
			}
			return code
		}
		if line == "" {
			continue
		}
		cmd, rest, _ := strings.Cut(line, " ")
		rest = strings.TrimSpace(rest)
		switch strings.ToLower(cmd) {
		case "q", "quit", "exit":
			return code
		case "h", "help", "?":
			u.print(promptHelp)
			continue
		case "o", "options", "option":
			if !a.options(c, v) {
				return code
			}
			continue
		case "set":
			key, val, _ := strings.Cut(rest, " ")
			a.change(v, key, val)
			continue
		case "reset":
			a.reset(v, rest)
			continue
		case "login":
			if rest == "" {
				if rest, err = c.read("site: ", false); err != nil || rest == "" {
					continue
				}
			}
			a.askLogin(c, rest)
			continue
		case "setup":
			a.setup(c, true, false)
			a.prepare()
			continue
		case "open":
			if last == "" {
				if saves := findSaves(a.folder(v)); len(saves) > 0 {
					last = saves[0]
				}
			}
			a.open(last)
			continue
		case "list", "verify", "prune":
			a.command(cmd, rest, v)
			continue
		}

		inv, err := parseArgs(splitArgs(line))
		if err != nil {
			u.fail("%v", err)
			continue
		}
		if bad := notLinks(inv.links); bad != "" || len(inv.links) == 0 {
			u.fail("%q is not a link or a command. Type help for a list.", line)
			continue
		}
		merged := v.clone()
		for key, val := range inv.vals {
			merged[key] = val
		}
		inv.vals = merged
		u.print(u.dim("To run this again without setup, run:"))
		u.print("  " + printable(commandLine(selfCommand(), runtime.GOOS, inv)))
		code = a.saveAll(inv)
		u.quiet = false
		last = ""
		a.prepare()
	}
}

const promptHelp = `  LINK [LINK...]     save pages; options can follow, e.g. LINK --range 1-10
  options            see and change all options
  set NAME VALUE     change one option, e.g. set mode page
  reset [NAME]       back to the default
  login SITE         remember a user name and password
  list [WORD]        show saves
  open               open the latest save in your browser
  verify [FOLDER]    check saves for damaged files
  prune              free space used by deleted saves
  setup              download gallery-dl's requirements
  quit               or press Ctrl-D`

func notLinks(links []string) string {
	for _, l := range links {
		if !strings.Contains(l, ".") && !strings.Contains(l, ":") {
			return l
		}
	}
	return ""
}

func (a *app) change(v values, key, val string) bool {
	if n, err := strconv.Atoi(key); err == nil && n > 0 && n <= len(promptSettings()) {
		key = promptSettings()[n-1].key
	}
	if s := findSetting(key); s == nil || s.group == "Login" && (key == "username" || key == "password") {
		a.ui.fail("there is no option called %q", key)
		return false
	}
	if err := v.set(key, val); err != nil {
		a.ui.fail("%v", err)
		return false
	}
	a.storeSettings(v)
	shown := v.get(key)
	if shown == "" {
		shown = "not set"
	}
	a.ui.print(fmt.Sprintf("  %s: %s", key, a.ui.green(printable(shown))))
	return true
}

func (a *app) reset(v values, key string) {
	if key == "" {
		for k := range v {
			delete(v, k)
		}
		a.storeSettings(v)
		a.ui.print("  all options are back to their defaults")
		return
	}
	a.change(v, key, "")
}

// promptSettings leaves out logins, which have their own command.
func promptSettings() []setting {
	var out []setting
	for _, s := range settings {
		if s.key != "username" && s.key != "password" {
			out = append(out, s)
		}
	}
	return out
}

// options is the settings menu. It returns false when input has ended.
func (a *app) options(c *console, v values) bool {
	u := a.ui
	list := promptSettings()
	show := func() {
		var b strings.Builder
		group := ""
		for i, s := range list {
			if s.group != group {
				group = s.group
				b.WriteString(u.bold(group) + "\n")
			}
			val := v.get(s.key)
			if val == "" {
				val = "-"
			}
			val = fmt.Sprintf("%-10s", printable(shorten(val, 24)))
			if _, changed := v[s.key]; changed {
				val = u.green(val)
			}
			help := s.help
			if s.choices != "" && s.choices != "off on" && s.choices != "on off" && !strings.Contains(help, ":") {
				help += " (" + strings.ReplaceAll(s.choices, " ", ", ") + ")"
			}
			fmt.Fprintf(&b, "  %2d %-14s %s %s\n", i+1, s.key, val, u.dim(help))
		}
		u.print(strings.TrimRight(b.String(), "\n"))
		u.print(u.dim("Type a number or name to change it, reset for defaults, Enter to go back."))
	}
	show()
	for {
		line, err := c.read("option: ", false)
		if err != nil {
			return false
		}
		key, val, hasVal := strings.Cut(strings.Replace(line, "=", " ", 1), " ")
		val = strings.TrimSpace(val)
		switch key {
		case "", "back", "q", "quit":
			return true
		case "reset":
			a.reset(v, val)
			continue
		case "show", "options":
			show()
			continue
		}
		if n, err := strconv.Atoi(key); err == nil && n > 0 && n <= len(list) {
			key = list[n-1].key
		}
		s := findSetting(key)
		if s == nil {
			u.fail("there is no option called %q", key)
			continue
		}
		if !hasVal || val == "" {
			if s.choices == "off on" || s.choices == "on off" {
				val = map[bool]string{true: "off", false: "on"}[v.on(key)]
			} else {
				hint := s.help
				if s.choices != "" {
					hint = strings.ReplaceAll(s.choices, " ", ", ")
				}
				u.print(u.dim("  " + hint + ". Empty for the default."))
				if val, err = c.read("  "+key+": ", false); err != nil {
					return false
				}
			}
		}
		a.change(v, key, val)
	}
}

func (a *app) askLogin(c *console, target string) int {
	link, err := parseLink(target)
	if err != nil || link.Hostname() == "" {
		a.ui.fail("%q is not a site", target)
		return exitFailed
	}
	host := site(link.Hostname())
	name, err := c.read("  user name for "+host+": ", false)
	if err != nil || name == "" {
		return exitFailed
	}
	pass, err := c.read("  password (hidden): ", true)
	if err != nil {
		return exitFailed
	}
	if err := a.vault.saveLogin(host, login{name, pass}); err != nil {
		a.ui.fail("could not write to .credentials: %v", err)
		return exitFailed
	}
	a.ui.print("  stored in " + a.shortPath(a.vault.loginFile()) + ", readable only by you")
	return exitOK
}

func (a *app) command(name, arg string, v values) int {
	dir := a.folder(v)
	switch name {
	case "verify":
		if arg != "" {
			dir = expandHome(arg)
		}
		return a.verify(dir)
	case "prune":
		n, freed := (&store{filepath.Join(dir, ".store")}).prune()
		a.ui.print(fmt.Sprintf("  removed %d files, freed %s", n, formatBytes(freed)))
	case "list":
		shown := 0
		for _, s := range findSaves(dir) {
			var d details
			if readJSON(filepath.Join(s, "details.json"), &d) != nil ||
				!strings.Contains(strings.ToLower(d.URL+" "+d.Title), strings.ToLower(arg)) {
				continue
			}
			shown++
			title := d.Title
			if title == "" {
				title = d.URL
			}
			mark := ""
			if !d.Complete {
				mark = a.ui.yellow(" (incomplete)")
			}
			a.ui.print(fmt.Sprintf("  %s  %s%s\n    %s", strings.Replace(filepath.Base(s), "_", " ", 1),
				printable(shorten(title, 70)), mark, a.ui.dim(a.shortPath(s))))
		}
		if shown == 0 {
			a.ui.print("  no saves yet")
		}
	}
	return exitOK
}

func (a *app) open(save string) {
	if save == "" {
		a.ui.fail("nothing saved yet")
		return
	}
	var d details
	readJSON(filepath.Join(save, "details.json"), &d)
	target := save
	if d.Open != "" && filepath.IsLocal(filepath.FromSlash(d.Open)) {
		target = filepath.Join(save, filepath.FromSlash(d.Open))
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	detach(cmd)
	if err := cmd.Start(); err != nil {
		a.ui.fail("could not open %s: %v", target, err)
		return
	}
	go cmd.Wait()
	a.ui.print("  opening " + a.shortPath(target))
}
