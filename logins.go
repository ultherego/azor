package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// Login sessions from logind. A logout ends the user's session even when the
// user's services, and Azor with them, go on (lingering), so it cannot be
// told from the stop of the service manager alone. Every sample only the
// names in logind's session directory are read, as sd-login does; loginctl is
// asked which of them are the user's own only when the names change. User
// names, seats and terminals are not kept.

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
