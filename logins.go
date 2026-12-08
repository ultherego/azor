package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Login sessions from logind. A logout ends the user's session even when the
// user's services, and Azor with them, go on (lingering), so it cannot be
// told from the stop of the service manager alone. Every sample only the
// names in logind's session directory are read, as sd-login does; loginctl is
// asked which of them are the user's own only when the names change. Who has
// the screen (you, another user, the login screen) and the user's shells
// opened from another user's login (su, sudo) are followed too. User names,
// seats and terminals are not kept.

// runRoot can point tests at a fake /run.
func runRoot() string {
	if r := os.Getenv("AZOR_TEST_RUN"); r != "" {
		return r
	}
	return "/run"
}

// shellWalk is how often, in seconds, the other users' cgroups are walked
// whole while someone else is logged in.
const shellWalk = 60

type logins struct {
	names string          // the session names last read
	mine  map[string]bool // the user's own sessions; nil until the first read
	off   bool            // loginctl is missing or gives no JSON

	seat   string          // who has the screen, as seatState says
	shells map[string]bool // the user's shells in other users' logins; nil until the first read
	kids   map[string]bool // the user's programs under those shells: one becomes a shell when its parent ends
	slices string          // the other users' slices at the last read
	walked int64           // when their cgroups were last walked
	last   []int           // the processes new at the last call, looked at once more
	setuid map[string]bool // root's programs in those logins (su, pkexec) that may become the user's
}

func newLogins() *logins { return &logins{names: "\x00"} } // the first check reads

// sessionNames lists logind's sessions; ok is false when the directory
// cannot be read.
func sessionNames(root string) (string, bool) {
	es, err := os.ReadDir(root + "/systemd/sessions")
	if err != nil {
		return "", false
	}
	var n []string
	for _, e := range es {
		if !strings.Contains(e.Name(), ".") { // not the helper files next to them
			n = append(n, e.Name())
		}
	}
	sort.Strings(n)
	return strings.Join(n, " "), true
}

// userSessions returns the sessions of uid in which a person logged in (not
// the service manager's own, nor a greeter's).
func userSessions(uid int) (map[string]bool, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "loginctl", "list-sessions", "--json=short", "--no-pager").Output()
	if err != nil {
		return nil, false
	}
	var ss []struct {
		Session string `json:"session"`
		UID     int    `json:"uid"`
		Class   string `json:"class"`
	}
	if json.Unmarshal(b, &ss) != nil {
		return nil, false
	}
	m := map[string]bool{}
	for _, s := range ss {
		if s.UID == uid && s.Class == "user" && s.Session != "" {
			m[cleanTo(s.Session, 16)] = true
		}
	}
	return m, true
}

// check returns the user's sessions that ended and began since the last
// call; the first call only takes the current ones as known.
func (l *logins) check() (ended, began []string) {
	if l.off {
		return
	}
	names, ok := sessionNames(runRoot())
	if !ok || names == l.names {
		return
	}
	l.names = names
	cur, ok := userSessions(os.Getuid())
	if !ok {
		l.off = l.mine == nil // never worked: do not start loginctl again
		return
	}
	if l.mine != nil {
		for s := range l.mine {
			if !cur[s] {
				ended = append(ended, s)
			}
		}
		for s := range cur {
			if !l.mine[s] {
				began = append(began, s)
			}
		}
	}
	l.mine = cur
	sort.Strings(ended)
	sort.Strings(began)
	return
}

// cgroupRoot can point tests at a fake cgroup tree.
func cgroupRoot() string {
	if r := os.Getenv("AZOR_TEST_CGROUP"); r != "" {
		return r
	}
	return "/sys/fs/cgroup"
}

// keyValues reads logind's KEY=value state files.
func keyValues(s string) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			m[k] = v
		}
	}
	return m
}

// seatState tells who has the screen of the first seat: "you", "another
// user", "login screen" or "nobody"; "" when there is no seat. Only the
// session class and user number are read, never names.
func seatState(root string, uid int) string {
	seat := readStr(root + "/systemd/seats/seat0")
	if seat == "" {
		return ""
	}
	a := keyValues(seat)["ACTIVE"]
	if a == "" || strings.ContainsAny(a, "/.") {
		return "nobody"
	}
	s := keyValues(readStr(root + "/systemd/sessions/" + a))
	switch {
	case s["CLASS"] == "greeter":
		return "login screen"
	case s["UID"] == "":
		return "nobody" // the session ended between the two reads
	case s["UID"] == strconv.Itoa(uid):
		return "you"
	}
	return "another user"
}

// owner returns the user number of a process, or -1.
func owner(proc, pid string) int {
	fi, err := os.Stat(proc + "/" + pid)
	if err != nil {
		return -1
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}

// parent returns the parent process number from /proc/PID/stat.
func parent(proc, pid string) string {
	s := readStr(proc + "/" + pid + "/stat")
	if i := strings.LastIndexByte(s, ')'); i >= 0 {
		if f := strings.Fields(s[i+1:]); len(f) > 1 {
			return f[1]
		}
	}
	return ""
}

// foreignShells finds programs of uid started inside another user's login,
// as su or sudo do: only the first of each tree, by process number. Other
// users' cgroups are listed, their programs are not looked into.
func foreignShells(cg, proc string, uid int) (out, kids, setuid map[string]bool) {
	out, kids, setuid = map[string]bool{}, map[string]bool{}, map[string]bool{}
	var walk func(dir string)
	walk = func(dir string) {
		for _, pid := range strings.Fields(readStr(dir + "/cgroup.procs")) {
			if o := procOwner(proc, pid); o != uid {
				if o == 0 {
					setuid[pid] = true
				}
				continue
			}
			if pp := parent(proc, pid); pp != "" && procOwner(proc, pp) == uid {
				kids[pid] = true // a child of a shell already counted
				continue
			}
			out[pid] = true
		}
		for _, d := range subdirs(dir, nil) {
			walk(dir + "/" + d)
		}
	}
	for _, u := range otherSlices(cg, uid) {
		walk(cg + "/user.slice/" + u)
	}
	return
}

// otherSlices lists the cgroup slices of the users other than uid.
func otherSlices(cg string, uid int) (out []string) {
	mine := "user-" + strconv.Itoa(uid) + ".slice"
	for _, u := range subdirs(cg+"/user.slice", nil) {
		if strings.HasPrefix(u, "user-") && u != mine {
			out = append(out, u)
		}
	}
	return
}

// foreignCgroup tells whether /proc/PID/cgroup text places the process in
// the slice of a user other than uid.
func foreignCgroup(text string, uid int) bool {
	for text != "" {
		var l string
		l, text, _ = strings.Cut(text, "\n")
		if p, ok := strings.CutPrefix(l, "0::/user.slice/user-"); ok {
			id, _, ok := strings.Cut(p, ".slice")
			return ok && id != "" && id != strconv.Itoa(uid)
		}
	}
	return false
}

// shellKind tells whether pid is a program of uid inside another user's
// login: the first of its tree there (a shell), or one under it; or root's
// there (setuid), which su or pkexec is until it takes the user's number.
func shellKind(proc, pid string, uid int) (shell, kid, setuid bool) {
	o := procOwner(proc, pid)
	if o != uid && o != 0 || !foreignCgroup(readStr(proc+"/"+pid+"/cgroup"), uid) {
		return false, false, false
	}
	if o != uid {
		return false, false, true
	}
	if pp := parent(proc, pid); pp != "" && procOwner(proc, pp) == uid {
		return false, true, false
	}
	return true, false, false
}

// procOwner is owner; tests set it to stand for root's programs.
var procOwner = owner

// others follows the screen's owner and the user's shells in other users'
// logins. It runs every sample, after the processes are listed; it returns
// the events to store. fresh are the processes that listing read for the
// first time, when listed: then only they are looked at (and once more at
// the next sample, as su's child takes the user's number just after it
// starts), with the shells and their programs found before; the other
// users' cgroups are walked once a minute and when someone logs in or out,
// for a program that became the user's later still. Without a listing
// every sample walks them: a desktop's tree is hundreds of files, which
// costs as much as the rest of Azor.
func (l *logins) others(t int64, fresh []int, listed bool) (out []Record) {
	uid := os.Getuid()
	if s := seatState(runRoot(), uid); s != "" {
		if l.seat != "" && s != l.seat {
			out = append(out, Record{T: t, Type: "event", Kind: "seat", Key: "screen", Old: l.seat, New: s})
		}
		l.seat = s
	}
	cg, proc := cgroupRoot(), procRoot()
	slices := strings.Join(otherSlices(cg, uid), " ")
	cur, kids, setuid := map[string]bool{}, map[string]bool{}, map[string]bool{}
	switch {
	case slices == "": // nobody else is logged in
	case !listed || l.shells == nil || slices != l.slices || t-l.walked >= shellWalk || t < l.walked:
		cur, kids, setuid = foreignShells(cg, proc, uid)
		l.walked = t
	default:
		look := func(p string) {
			if cur[p] || kids[p] || setuid[p] {
				return
			}
			switch shell, kid, su := shellKind(proc, p, uid); {
			case shell:
				cur[p] = true
			case kid:
				kids[p] = true
			case su:
				setuid[p] = true
			}
		}
		for _, pid := range fresh {
			look(strconv.Itoa(pid))
		}
		for _, pid := range l.last {
			look(strconv.Itoa(pid))
		}
		for p := range l.shells { // still there; a reused number is looked at as a new one
			look(p)
		}
		for p := range l.kids { // a program whose shell ended is now one
			look(p)
		}
		for p := range l.setuid { // root's, until it takes the user's number
			look(p)
		}
	}
	l.last = append(l.last[:0], fresh...)
	l.slices, l.kids, l.setuid = slices, kids, setuid
	if l.shells != nil {
		for _, p := range sortedKeys(cur) {
			if !l.shells[p] {
				out = append(out, Record{T: t, Type: "event", Kind: "su", Key: p, New: "started"})
			}
		}
		for _, p := range sortedKeys(l.shells) {
			if !cur[p] {
				out = append(out, Record{T: t, Type: "event", Kind: "su", Key: p, New: "ended"})
			}
		}
	}
	l.shells = cur
	return
}
