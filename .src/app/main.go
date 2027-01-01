// gallery-dla saves web pages and their media so they stay readable after
// the original is gone.
package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
)

// flags.json lists gallery-dl's options and whether they take a value.
//
//go:embed flags.json
var flagsJSON []byte

var engineFlags = func() map[string]bool {
	m := map[string]bool{}
	json.Unmarshal(flagsJSON, &m)
	return m
}()

// These make gallery-dl print something instead of saving, so it runs alone.
var plainFlags = strings.Fields(`-g --get-urls -G --resolve-urls -j --dump-json -J --resolve-json
	-s --simulate -E --extractor-info -K --list-keywords -N --print --Print --list-modules
	--list-extractors --config-create --config-status --config-open --cache-status --cache-show
	--cache-clear --cache-vacuum --clear-cache --cookies-export -S --server -U --update --update-check`)

type invocation struct {
	links []string
	vals  values
	given []string // settings named on the command line, defaults included
	extra []string // passed on to gallery-dl
	plain bool
	help  bool
	about bool
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	a := &app{home: homeDir(), ui: newUI()}
	a.vault = vault{filepath.Join(a.home, ".credentials")}
	defer a.close()

	if len(args) == 0 {
		return a.prompt()
	}
	switch args[0] {
	case "help":
		a.ui.print(usage())
		return exitOK
	case "gallery-dl":
		return a.plain(args[1:])
	case "login":
		if len(args) != 2 {
			a.ui.fail("usage: %s login SITE", selfCommand())
			return exitFailed
		}
		return a.askLogin(newConsole(), args[1])
	case "setup":
		if !a.setup(newConsole(), true, len(args) > 1 && args[1] == "--yes") {
			return exitFailed
		}
		return exitOK
	case "list", "verify", "prune":
		inv, err := parseArgs(args[1:])
		if err != nil {
			a.ui.fail("%v", err)
			return exitFailed
		}
		return a.command(args[0], strings.Join(inv.links, " "), inv.vals)
	}

	inv, err := parseArgs(args)
	if err != nil {
		a.ui.fail("%v", err)
		a.ui.fail("see all options with: %s --help", selfCommand())
		return exitFailed
	}
	switch {
	case inv.help:
		a.ui.print(usage())
		return exitOK
	case inv.about:
		a.ui.print("gallery-dla " + version)
		return exitOK
	case inv.plain:
		return a.plain(args)
	case len(inv.links) == 0:
		a.ui.fail("no link given")
		return exitFailed
	}
	var c *console
	if interactive() {
		c = newConsole()
	}
	a.setup(c, false, false)
	return a.saveAll(inv)
}

func notifyInterrupt() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func (a *app) saveAll(inv *invocation) int {
	a.ui.level(inv.vals.get("output"))
	code := exitOK
	for i, link := range inv.links {
		if inv.vals.get("mode") != "page" {
			a.prepare()
		}
		if len(inv.links) > 1 {
			a.ui.info("%s %s", a.ui.dim(fmt.Sprintf("[%d/%d]", i+1, len(inv.links))), printable(link))
		}
		ctx, stop := notifyInterrupt()
		code = max(code, a.save(ctx, link, inv.vals, inv.extra))
		interrupted := ctx.Err() != nil
		stop()
		if interrupted {
			break
		}
	}
	return code
}

// homeDir is where archive/ and .credentials/ live: next to the executable,
// or in the current folder if that is not writable.
func homeDir() string {
	if dir := os.Getenv("GALLERY_DLA_HOME"); dir != "" {
		return dir
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		dir := projectDir(filepath.Dir(exe))
		if f, err := os.CreateTemp(dir, ".gdla-*"); err == nil {
			f.Close()
			os.Remove(f.Name())
			return dir
		}
	}
	wd, _ := os.Getwd()
	return wd
}

// projectDir returns the project folder for a build in releases/VERSION, so
// logins never end up among the files meant for uploading.
func projectDir(dir string) string {
	root := filepath.Dir(filepath.Dir(dir))
	if filepath.Base(filepath.Dir(dir)) == "releases" && fileSize(filepath.Join(root, ".src", "build.py")) >= 0 {
		return root
	}
	return dir
}

// plain runs gallery-dl by itself.
func (a *app) plain(args []string) int {
	if err := a.vault.init(); err != nil {
		a.ui.fail("%v", err)
		return exitFailed
	}
	cmd, err := a.eng.cmd(append([]string{"raw", "--cache-file", filepath.Join(a.vault.dir, "cache.sqlite3")}, args...)...)
	if err != nil {
		a.ui.fail("%v", err)
		return exitFailed
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// Ctrl-C is for gallery-dl. Ignoring it here would be inherited.
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	defer signal.Stop(ch)
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil {
			return cmd.ProcessState.ExitCode()
		}
		a.ui.fail("%v", err)
		return exitFailed
	}
	return exitOK
}

// parseArgs sorts a command line into links, settings and gallery-dl options.
func parseArgs(args []string) (*invocation, error) {
	inv := &invocation{vals: values{}}
	set := func(key, val string) error {
		inv.given = append(inv.given, key)
		return inv.vals.set(key, val)
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			inv.links = append(inv.links, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			inv.links = append(inv.links, arg)
			continue
		}
		name, val, hasVal := arg, "", false
		if strings.HasPrefix(arg, "--") {
			name, val, hasVal = strings.Cut(arg, "=")
		} else if len(arg) > 2 {
			name = arg[:2]
			if takesValue(name) {
				val, hasVal = arg[2:], true
			} else { // -vq means -v -q
				rest := "-" + arg[2:]
				args = append(args[:i:i], append([]string{name, rest}, args[i+1:]...)...)
			}
		}
		next := func() error {
			if hasVal {
				return nil
			}
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a value", name)
			}
			i++
			val = args[i]
			return nil
		}

		switch name {
		case "-h", "--help":
			inv.help = true
			continue
		case "--version":
			inv.about = true
			continue
		case "-q", "--quiet":
			set("output", "quiet")
			continue
		case "-v", "--verbose":
			set("output", "verbose")
			continue
		case "--debug":
			set("output", "debug")
			continue
		case "--no-check-certificate":
			set("check-cert", "off")
			continue
		case "-4", "--force-ipv4", "-6", "--force-ipv6":
			set("ip", name[len(name)-1:])
			continue
		case "-i", "--input-file":
			if err := next(); err != nil {
				return nil, err
			}
			links, err := readLinks(val)
			if err != nil {
				return nil, err
			}
			inv.links = append(inv.links, links...)
			continue
		}

		key := aliases[name]
		if s := findSetting(strings.TrimPrefix(name, "--")); s != nil && strings.HasPrefix(name, "--") {
			key = s.key
		}
		if key != "" {
			s := findSetting(key)
			onOff := s.choices == "off on" || s.choices == "on off"
			if onOff && !hasVal && (i+1 >= len(args) || !contains([]string{"on", "off"}, args[i+1])) {
				val, hasVal = "on", true // --scripts alone
			}
			if err := next(); err != nil {
				return nil, err
			}
			if err := set(key, val); err != nil {
				return nil, err
			}
			continue
		}

		valued, known := engineFlags[name]
		if !known {
			return nil, fmt.Errorf("unknown option %s", name)
		}
		if contains(plainFlags, name) {
			inv.plain = true
		}
		if valued {
			if err := next(); err != nil {
				return nil, err
			}
			inv.extra = append(inv.extra, name)
			inv.extra = append(inv.extra, val)
		} else {
			inv.extra = append(inv.extra, name)
		}
	}
	return inv, nil
}

func takesValue(name string) bool { return aliases[name] != "" || engineFlags[name] }

// readLinks reads one link per line, ignoring empty lines and # comments.
func readLinks(path string) ([]string, error) {
	f := os.Stdin
	if path != "-" {
		var err error
		if f, err = os.Open(expandHome(path)); err != nil {
			return nil, err
		}
		defer f.Close()
	}
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && line[0] != '#' {
			out = append(out, line)
		}
	}
	return out, sc.Err()
}

// selfCommand is how to call this program from the current folder.
func selfCommand() string {
	exe := os.Args[0]
	if !strings.ContainsAny(exe, `/\`) && runtime.GOOS != "windows" {
		return exe // found through PATH
	}
	sep := string(filepath.Separator)
	abs, err := filepath.Abs(exe)
	if real, err1 := os.Executable(); err1 == nil && runtime.GOOS == "windows" {
		abs, err = real, nil
	}
	if wd, err1 := os.Getwd(); err == nil && err1 == nil {
		if rel, err := filepath.Rel(wd, abs); err == nil && filepath.IsLocal(rel) {
			return quoteArg("."+sep+rel, runtime.GOOS)
		}
	}
	return quoteArg(abs, runtime.GOOS)
}

var plainArg = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quoteArg quotes an argument for the system's usual shell.
func quoteArg(s, goos string) string {
	if goos == "windows" {
		if s != "" && !strings.ContainsAny(s, " \t&|<>^()'\"`$%;,@{}") {
			return s
		}
		if strings.ContainsAny(s, "$`%") && !strings.Contains(s, "'") {
			return "'" + s + "'" // PowerShell would expand these
		}
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	if plainArg.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// over returns base with the options of this command line on top.
func (inv *invocation) over(base values) values {
	merged := base.clone()
	for _, key := range inv.given {
		if val, ok := inv.vals[key]; ok {
			merged[key] = val
		} else {
			delete(merged, key)
		}
	}
	return merged
}

// commandLine spells out a save as one command. Logins are left out, they
// are read from .credentials.
func commandLine(self, goos string, inv *invocation) string {
	parts := []string{self}
	for _, s := range settings {
		val, ok := inv.vals[s.key]
		if !ok || s.key == "username" || s.key == "password" || s.key == "ask" {
			continue
		}
		parts = append(parts, "--"+s.key, quoteArg(val, goos))
	}
	for _, e := range inv.extra {
		parts = append(parts, quoteArg(e, goos))
	}
	for _, l := range inv.links {
		parts = append(parts, quoteArg(l, goos))
	}
	return strings.Join(parts, " ")
}

func usage() string {
	self := selfCommand()
	var b strings.Builder
	fmt.Fprintf(&b, `gallery-dla %s: save web pages and their media

  %s                    ask for links and options
  %s [OPTIONS] LINK...  save right away (@name works for X profiles)
  %s setup              download what is needed (--yes: without asking)
  %s login SITE         remember a user name and password
  %s list               show all saves
  %s verify [FOLDER]    check saves for damaged files
  %s prune              free space used by deleted saves
  %s gallery-dl ...     run plain gallery-dl
`, version, self, self, self, self, self, self, self, self)
	group := ""
	for _, s := range settings {
		if s.group != group {
			group = s.group
			fmt.Fprintf(&b, "\n%s\n", group)
		}
		help := s.help
		if s.key == "password" {
			help = "password for --username (visible to other programs, prefer: login SITE)"
		}
		if s.choices != "" && !strings.Contains(help, ":") {
			help += " (" + strings.ReplaceAll(s.choices, " ", "/") + ")"
		}
		if s.def != "" {
			help += " [" + s.def + "]"
		}
		fmt.Fprintf(&b, "  --%-15s %s\n", s.key, help)
	}
	b.WriteString("\n  -i FILE           read links from a file\n  -q, -v            print less, print more\n\ngallery-dl's own options work too. List them with: " + self + " gallery-dl --help")
	return b.String()
}
