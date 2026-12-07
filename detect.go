package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Nothing in this file knows the name of a desktop, program or configuration
// file: the running system is asked instead.

// session asks logind for the desktop name and session type, so that the
// session environment, which may hold secrets, is never read.
func session() (desktop, kind string) {
	ask := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		b, err := exec.CommandContext(ctx, "loginctl", args...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	id := ask("show-user", strconv.Itoa(os.Getuid()), "-p", "Display", "--value")
	if id == "" {
		return
	}
	return parseSession(ask("show-session", id, "-p", "Type", "-p", "Desktop"))
}

func parseSession(s string) (desktop, kind string) {
	for _, l := range strings.Split(s, "\n") {
		if v, ok := strings.CutPrefix(l, "Desktop="); ok {
			desktop = v
		}
		if v, ok := strings.CutPrefix(l, "Type="); ok {
			kind = v
		}
	}
	return
}

var hexEscape = regexp.MustCompile(`\\x[0-9a-f]{2}`)

// unescape turns a systemd unit name such as a\x2db into a-b.
func unescape(s string) string {
	return hexEscape.ReplaceAllStringFunc(s, func(x string) string {
		n, err := strconv.ParseUint(x[2:], 16, 8)
		if err != nil || n < 32 {
			return x
		}
		return string(rune(n))
	})
}

func userCgroup() string {
	u := strconv.Itoa(os.Getuid())
	return "/sys/fs/cgroup/user.slice/user-" + u + ".slice/user@" + u + ".service"
}

// --- configuration files ---

var (
	configExt  = regexp.MustCompile(`(?i)(\.(conf|cfg|ini|toml|ya?ml|jsonc?|kdl|lua|css|fish|vim|xml|rules|preset|theme|service|timer|desktop|list)|rc|/config)$`)
	sensitive  = regexp.MustCompile(`(?i)(token|secret|credential|passw|passphrase|(^|[/._-])pass([/._-]|$)|auth|cookie|session|login|key(s|ring)?\b|\.pem|\.env|shadow|wallet|vault|history|cache|\.lock$|hosts\.|\bssh|sshd|gnupg|\bgpg|rclone|\bgh\b|docker|kube|\baws\b|vpn|wireguard|borg|restic|keepass|bitwarden|1password|polkit|\bpam\.d|sudo)`)
	backupName = regexp.MustCompile(`(?i)(\.bak|\.backup|\.orig|\.old|\.tmp|\.swp|~$|\.pac(new|save)$)`)
)

// profileMarks betray an application data profile rather than configuration.
var profileMarks = []string{"Cookies", "Local Storage", "IndexedDB", "Cache", "GPUCache", "databases", "profiles.ini", "prefs.js", "Preferences", "storage"}

const (
	perProgram = 60
	maxFiles   = 1500
)

func isProfile(dir string) bool {
	for _, n := range profileMarks {
		if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
			return true
		}
	}
	return false
}

func wanted(rel string) bool {
	return configExt.MatchString("/"+rel) && !sensitive.MatchString(rel) && !backupName.MatchString(rel)
}

// normal makes names such as "Foo", "foorc" and "foo-git" comparable.
func normal(s string) string {
	s = strings.ToLower(s)
	for _, x := range []string{".conf", ".toml", ".ini", ".json", ".yaml", ".yml", ".xml"} {
		s = strings.TrimSuffix(s, x)
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "rc"), "-git")
	return strings.TrimSuffix(strings.ReplaceAll(s, "-", ""), ".0") // gtk-3.0 is gtk3
}

// standard entries of the freedesktop and systemd specifications belong to no program.
var standard = []string{"autostart", "environment.d", "mimeapps.list", "user-dirs.dirs"}

// userConfigs groups configuration by program: an entry counts when its name
// matches something installed or running.
func userConfigs(home string, known map[string]bool) map[string][]string {
	out := map[string][]string{}
	es, _ := os.ReadDir(home)
	for _, e := range es {
		name := e.Name()
		if !known[normal(name)] || sensitive.MatchString(name) || forbidden.MatchString(name) {
			continue
		}
		p := filepath.Join(home, name)
		i, err := os.Stat(p)
		if err != nil {
			continue
		}
		if i.Mode().IsRegular() {
			if wanted(name) {
				out[name] = append(out[name], p)
			}
			continue
		}
		if !i.IsDir() || isProfile(p) {
			continue
		}
		p = p + "/"
		filepath.WalkDir(p, func(f string, d os.DirEntry, err error) error {
			if err != nil || len(out[name]) >= perProgram {
				return filepath.SkipDir
			}
			rel := strings.TrimPrefix(f, p)
			if d.IsDir() {
				if f != p && (strings.Count(rel, "/") >= 2 || strings.HasPrefix(d.Name(), ".") || sensitive.MatchString(d.Name()) || isProfile(f)) {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() && wanted(rel) {
				out[name] = append(out[name], f)
			}
			return nil
		})
	}
	return out
}

// packages returns installed package names and the /etc files that pacman
// itself marks as configuration.
func packages(db string) (names map[string]bool, conf []string) {
	names, conf, _ = readPackages(db)
	return
}

// readPackages also tells if every package's file list could be read: a
// package manager creates the folder of a package before it writes the list.
func readPackages(db string) (names map[string]bool, conf []string, complete bool) {
	names = map[string]bool{}
	es, err := os.ReadDir(db)
	complete = err == nil
	for _, e := range es {
		f := strings.Split(e.Name(), "-")
		if len(f) < 3 {
			continue
		}
		n := strings.Join(f[:len(f)-2], "-")
		names[normal(n)] = true
		for _, part := range strings.SplitN(n, "-", 2)[:1] { // dux-shell -> dux
			if len(part) > 2 {
				names[normal(part)] = true
			}
		}
		out, ok := readBackup(filepath.Join(db, e.Name(), "files"))
		complete = complete && ok
		conf = append(conf, out...)
	}
	return
}

func backupList(path string) []string {
	out, _ := readBackup(path)
	return out
}

// readBackup also tells if the whole list could be read.
func readBackup(path string) ([]string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	defer fadvise(f, 4)
	fadvise(f, 1)
	// The section is at the end; skip the long file list of big packages.
	if i, err := f.Stat(); err == nil && i.Size() > 16<<10 {
		f.Seek(-16<<10, io.SeekEnd)
		out, found, tail, err := backupSection(f)
		if err != nil || found || !tail {
			return out, err == nil
		}
		f.Seek(0, io.SeekStart) // the section is longer than that
	}
	out, _, _, err := backupSection(f)
	return out, err == nil
}

// backupSection also tells if the header was seen and if the last line looks
// like a part of the section (a path, a tab and a checksum).
func backupSection(r io.Reader) (out []string, found, tail bool, err error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l := sc.Text()
		if l == "%BACKUP%" {
			found = true
			continue
		}
		p, _, tab := strings.Cut(l, "\t")
		if l != "" {
			tail = tab
		}
		if found && strings.HasPrefix(p, "etc/") && !sensitive.MatchString(p) {
			out = append(out, "/"+p)
		}
	}
	return out, found, tail, sc.Err()
}

// configScan remembers what to look at; the targets are found again every few minutes.
type configScan struct {
	home, db, etc string
	bins          []string
	services      *svcScan
	targets       map[string][]string // program -> files
	found         time.Time
	last          map[string]string
	noisy         map[string]int
	day           string
	pkgAt         time.Time       // when the package database last changed
	pkgNames      map[string]bool // what packages() found then
	pkgConf       []string
}

func newConfigScan() *configScan {
	return &configScan{home: filepath.Dir(filepath.Dir(configPaths()[1])), db: "/var/lib/pacman/local", etc: "/etc", bins: []string{"/usr/bin", filepath.Join(os.Getenv("HOME"), ".local", "bin")}, noisy: map[string]int{}}
}

// pkgs reads the package database again only when it changed. Reading the
// backup lists of every package was most of what Azor allocated; pacman adds
// or removes a folder in the database for every install, upgrade or removal,
// and that changes the folder's modification time. The lists are written
// after their folders, which does not change that time, so a result is kept
// only when pacman held no lock before and after the reading, the folder did
// not change meanwhile and every list could be read.
func (c *configScan) pkgs() (map[string]bool, []string) {
	i, err := os.Stat(c.db)
	if err != nil || c.pkgNames == nil || !i.ModTime().Equal(c.pkgAt) {
		free := c.unlocked()
		var complete bool
		c.pkgNames, c.pkgConf, complete = readPackages(c.db)
		c.pkgAt = time.Time{}
		if j, err2 := os.Stat(c.db); err == nil && err2 == nil && j.ModTime().Equal(i.ModTime()) && complete && free && c.unlocked() {
			c.pkgAt = i.ModTime()
		}
	}
	names := make(map[string]bool, len(c.pkgNames))
	for n := range c.pkgNames {
		names[n] = true
	}
	return names, c.pkgConf
}

// unlocked tells that pacman's lock file is certainly absent.
func (c *configScan) unlocked() bool {
	_, err := os.Stat(filepath.Join(filepath.Dir(c.db), "db.lck"))
	return errors.Is(err, fs.ErrNotExist)
}

func (c *configScan) discover(running []string) {
	known, conf := c.pkgs()
	for _, n := range append(running, standard...) {
		known[normal(n)] = true
	}
	for _, dir := range c.bins { // a program may be named unlike its package
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			known[normal(e.Name())] = true
		}
	}
	t := userConfigs(c.home, known)
	sys := map[string]bool{}
	for _, p := range conf {
		sys[p] = true
	}
	for _, g := range []string{"/*.d/*", "/*/*.d/*", "/default/*", "/*.conf"} {
		m, _ := filepath.Glob(c.etc + g)
		for _, p := range m {
			if !sensitive.MatchString(p) && !backupName.MatchString(p) && !strings.Contains(p, "/ssl/") && !strings.Contains(p, "/ca-") {
				sys[p] = true
			}
		}
	}
	for _, p := range sortedKeys(sys) {
		if i, err := os.Stat(p); err == nil && i.Mode().IsRegular() && len(t["/etc"]) < maxFiles {
			t["/etc"] = append(t["/etc"], p)
		}
	}
	for prog, files := range t {
		var ok []string
		for _, f := range files {
			if allowed(f) {
				ok = append(ok, f)
			}
		}
		t[prog] = ok
	}
	c.targets, c.found = t, time.Now()
}

// changes compares size and modification time only; no file is opened.
func (c *configScan) changes() (out []Record) {
	if d := time.Now().Format("2006-01-02"); d != c.day {
		c.day, c.noisy = d, map[string]int{} // the limit is per day
	}
	cur := map[string]string{}
	by := map[string][]string{}
	for prog, files := range c.targets {
		for _, f := range files {
			mark := "missing"
			if i, err := os.Stat(f); err == nil {
				mark = strconv.FormatInt(i.Size(), 36) + "." + strconv.FormatInt(i.ModTime().UnixNano(), 36)
			}
			cur[f] = mark
			old, seen := c.last[f]
			name := filepath.Base(f)
			if !seen && c.last != nil && mark != "missing" {
				name += " (new)" // found by a later detection
				seen, old = true, ""
			}
			if seen && old != mark {
				if c.noisy[f]++; c.noisy[f] <= 5 { // a file that changes all the time is not news
					by[prog] = append(by[prog], name)
				}
			}
		}
	}
	c.last = cur
	for _, prog := range sortedKeys(by) {
		fs := by[prog]
		sort.Strings(fs)
		if len(fs) > 6 {
			fs = append(fs[:6], "...")
		}
		out = append(out, Record{Type: "event", Kind: "config", Key: prog, New: strings.Join(fs, " ")})
	}
	return
}

// all lists every watched file.
func (c *configScan) all() (out []string) {
	for _, p := range sortedKeys(c.targets) {
		out = append(out, c.targets[p]...)
	}
	return
}
