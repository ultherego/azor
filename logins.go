package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

type logins struct {
	names string          // the session names last read
	mine  map[string]bool // the user's own sessions; nil until the first read
	off   bool            // loginctl is missing or gives no JSON

	seat   string          // who has the screen, as seatState says
	shells map[string]bool // the user's shells in other users' logins; nil until the first read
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
func foreignShells(cg, proc string, uid int) map[string]bool {
	out := map[string]bool{}
	es, err := os.ReadDir(cg + "/user.slice")
	if err != nil {
		return out
	}
	mine := "user-" + strconv.Itoa(uid) + ".slice"
	for _, e := range es {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "user-") || e.Name() == mine {
			continue
		}
		filepath.WalkDir(cg+"/user.slice/"+e.Name(), func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			for _, pid := range strings.Fields(readStr(p + "/cgroup.procs")) {
				if owner(proc, pid) != uid {
					continue
				}
				if pp := parent(proc, pid); pp != "" && owner(proc, pp) == uid {
					continue // a child of a shell already counted
				}
				out[pid] = true
			}
			return nil
		})
	}
	return out
}

// others follows the screen's owner and the user's shells in other users'
// logins. It runs every sample; it returns the events to store.
func (l *logins) others(t int64) (out []Record) {
	uid := os.Getuid()
	if s := seatState(runRoot(), uid); s != "" {
		if l.seat != "" && s != l.seat {
			out = append(out, Record{T: t, Type: "event", Kind: "seat", Key: "screen", Old: l.seat, New: s})
		}
		l.seat = s
	}
	cur := foreignShells(cgroupRoot(), procRoot(), uid)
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
