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

// Desktop notifications for alerts. Off unless switched on with
// `azor notify on`, which writes `notify = alerts` to the user's azor.conf.
// The daemon then calls notify-send when an alert starts, the same alert at
// most once in notifyRepeat. Nothing else is sent to the desktop.

const notifyRepeat = 10 * time.Minute

// sendNotify shows one notification; tests replace it.
var sendNotify = func(title, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "notify-send", "--app-name=Azor", "--urgency=normal", "--", title, body).Run()
}

// alertNotifier remembers when each alert was last shown.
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
	send := func() { sendNotify(title, strings.TrimSpace(body)) }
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
		fmt.Fprintln(w, "notifications:", state)
		if _, err := exec.LookPath("notify-send"); err != nil {
			fmt.Fprintln(w, "notify-send: not found (package libnotify)")
		}
		fmt.Fprintln(w, "switch: azor notify on|off; try it: azor notify test")
		return nil
	case "test":
		if _, err := exec.LookPath("notify-send"); err != nil {
			return fmt.Errorf("notify-send not found (package libnotify)")
		}
		if err := sendNotify("Azor: test", "Notifications work. Alerts will look like this."); err != nil {
			return fmt.Errorf("notify-send failed: %v", err)
		}
		fmt.Fprintln(w, "sent a test notification")
		return nil
	case "on", "off":
		value := "alerts"
		if what == "off" {
			value = "off"
		}
		p := configPaths()[1]
		if err := setConfigLine(p, "notify = "+value); err != nil {
			return err
		}
		fmt.Fprintf(w, "notifications %s in %s\n", what, short(p))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if exec.CommandContext(ctx, "systemctl", "--user", "try-restart", "azor.service").Run() == nil {
			fmt.Fprintln(w, "azor restarted")
		} else {
			fmt.Fprintln(w, "apply it with: systemctl --user restart azor")
		}
		return nil
	}
	return fmt.Errorf("usage: azor notify [on|off|test]")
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
