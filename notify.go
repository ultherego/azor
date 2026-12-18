package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Desktop notifications. Off unless switched on with `azor notify on`, which
// writes `notify = alerts` to the user's azor.conf, or `azor notify problems`
// (`notify = problems`). The daemon then calls notify-send when an alert
// starts, the same alert at most once in notifyRepeat; with `problems` also
// when something failed (see problemOf), the same thing at most once in
// problemRepeat. Nothing else is sent to the desktop.

const (
	notifyRepeat  = 10 * time.Minute
	problemRepeat = 6 * time.Hour
	problemsShown = 4 // in one notification; the rest is counted
)

// sendNotify shows one notification; tests replace it.
var sendNotify = func(urgency, title, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "notify-send", "--app-name=Azor", "--urgency="+urgency, "--", title, body).Run()
}

// alertNotifier remembers when each alert and problem was last shown.
type alertNotifier map[string]int64

// setBack moves the times kept with a clock set back by secs, so that an
// alert is not held back for that long.
func (n alertNotifier) setBack(secs int64) {
	for k := range n {
		n[k] -= secs
	}
}

// alert notifies r unless the same alert was shown within notifyRepeat. It
// does not wait for notify-send: a missing desktop session must not hold up
// the measurements.
func (n alertNotifier) alert(r Record, wait bool) {
	if r.Kind != "alert" {
		return
	}
	if t, ok := n[r.Key]; ok && r.T-t < int64(notifyRepeat.Seconds()) {
		return
	}
	n[r.Key] = r.T
	l, u := label(r.Key)
	title := "Azor: " + l
	body := fmt.Sprintf("%.1f %s at %s. Details: azor events 1h", r.Val, u, time.Unix(r.T, 0).Format("15:04:05"))
	send := func() { sendNotify("normal", title, strings.TrimSpace(body)) }
	if wait {
		send()
	} else {
		go send()
	}
}

// Kinds of kernel events worth interrupting for. Left out: errors of no known
// kind and USB, Bluetooth, SATA link and sound errors, which on many computers
// come at every start or when a device is plugged in.
var kernelProblem = regexp.MustCompile(`^(crashed \(|killed: |hung in |CPU stuck|kernel bug|GPU (hang|reset|error)|machine check|hardware error|NVMe |medium error|I/O (error|timeout)|(critical [a-z ]+|recoverable transport|protection) error$)`)

// problemOf tells what an event says has failed, or nothing: id is the same
// for a service and for the timer that started it.
func problemOf(r Record) (id, text string) {
	switch r.Kind {
	case "unit":
		if r.New == unitFailed {
			return strings.TrimSuffix(r.Key, ".service"), "service failed: " + strings.TrimSuffix(r.Key, ".service")
		}
	case "timer":
		if strings.HasPrefix(r.New, "failed") {
			n := strings.TrimPrefix(r.Key, "user ")
			return n, "scheduled job failed: " + n
		}
	case "kernel":
		if kernelProblem.MatchString(r.New) {
			return r.Key + " " + r.New, r.Key + ": " + r.New
		}
	case "health":
		if r.Key == "disk_health" && strings.HasPrefix(r.New, "warnings") {
			return r.Key, "disk health warning (SMART)"
		}
	}
	return "", ""
}

// endingNow tells whether the computer or the session is going down: programs
// that crash then are no news. Tests replace it.
var endingNow = func() bool { return sessionEnding() || shuttingDown() }

// problems shows what failed among the events of one read in a single
// notification, which stays until it is dismissed: unlike an alert, a failure
// is over in a moment and easily missed. Like alert, it does not wait.
func (n alertNotifier) problems(rs []Record, wait bool) {
	var texts []string
	var at int64
	for _, r := range rs {
		id, text := problemOf(r)
		if id == "" {
			continue
		}
		id = "problem " + id // apart from the alerts' keys
		if t, ok := n[id]; ok && r.T-t < int64(problemRepeat.Seconds()) {
			continue
		}
		n[id] = r.T
		if at == 0 {
			at = r.T
			if r.Kind == "kernel" && r.Val > 0 { // when the kernel wrote it
				at = int64(r.Val)
			}
		}
		texts = append(texts, text)
	}
	if len(texts) == 0 {
		return
	}
	title := "Azor: " + plural(float64(len(texts)), "problem")
	more := ""
	if k := len(texts) - problemsShown; k > 0 {
		texts, more = texts[:problemsShown], fmt.Sprintf("; and %d more", k)
	}
	body := fmt.Sprintf("%s%s (%s). Details: azor events 1h", strings.Join(texts, "; "), more, time.Unix(at, 0).Format("15:04"))
	send := func() {
		if !endingNow() {
			sendNotify("critical", title, body)
		}
	}
	if wait {
		send()
	} else {
		go send()
	}
}

var (
	notifyLine    = regexp.MustCompile(`^\s*notify\s*=`)
	notifyExample = regexp.MustCompile(`^#notify\s*=`)
)

// cmdNotify shows, switches or tests the notifications.
func cmdNotify(w io.Writer, args []string) error {
	cfg, _ := loadConfig()
	what := ""
	if len(args) > 0 {
		what = args[0]
	}
	switch what {
	case "":
		state := "off"
		if cfg.Notify {
			state = "on (alerts)"
		}
		if cfg.NotifyProblems {
			state = "on (alerts and problems)"
		}
		fmt.Fprintln(w, "notifications:", state)
		if _, err := exec.LookPath("notify-send"); err != nil {
			fmt.Fprintln(w, "notify-send: not found (package libnotify)")
		}
		fmt.Fprintln(w, "switch: azor notify on|problems|off; try it: azor notify test")
		return nil
	case "test":
		if _, err := exec.LookPath("notify-send"); err != nil {
			return fmt.Errorf("notify-send not found (package libnotify)")
		}
		if err := sendNotify("normal", "Azor: test", "Notifications work. Alerts will look like this."); err != nil {
			return fmt.Errorf("notify-send failed: %v", err)
		}
		fmt.Fprintln(w, "sent a test notification")
		return nil
	case "on", "problems", "off":
		value, said := what, what
		switch what {
		case "on":
			value = "alerts"
		case "problems":
			said = "on (alerts and problems)"
		}
		p := configPaths()[1]
		if err := setConfigLine(p, "notify = "+value); err != nil {
			return err
		}
		fmt.Fprintf(w, "notifications %s in %s\n", said, short(p))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if exec.CommandContext(ctx, "systemctl", "--user", "try-restart", "azor.service").Run() == nil {
			fmt.Fprintln(w, "azor restarted")
		} else {
			fmt.Fprintln(w, "apply it with: systemctl --user restart azor")
		}
		return nil
	}
	return fmt.Errorf("usage: azor notify [on|problems|off|test]")
}

// setConfigLine puts line in place of an existing notify line, or appends
// it; a missing file is first created from the sample, as `azor init` does.
func setConfigLine(p, line string) error {
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		b, err = []byte(sampleConfig), nil
	}
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	done := false
	for i, l := range lines {
		if notifyLine.MatchString(l) {
			if done {
				lines[i] = "" // a second notify line would win over the first
				continue
			}
			lines[i], done = line, true
		}
	}
	for i, l := range lines { // no setting yet: in place of the sample's example
		if !done && notifyExample.MatchString(l) {
			lines[i], done = line, true
		}
	}
	if !done {
		lines = append(lines, line)
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
