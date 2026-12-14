package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A session is one run of the daemon within one boot. Saving it lets the next
// start tell a reboot, a shutdown, a stop of Azor and an interruption apart,
// without root and without asking logind.

const sessionFile = "session.json"

type runInfo struct {
	Boot     string `json:"boot"`
	Start    int64  `json:"start"`
	Last     int64  `json:"last"`
	Stopped  bool   `json:"stopped,omitempty"`
	Shutdown bool   `json:"shutdown,omitempty"`
	// Minutes keeps, for each process name, the recent minutes one started
	// in, so that a restart of Azor in the same boot still knows routine names.
	Minutes map[string][]int64 `json:"minutes,omitempty"`
	// Kernel is the journal cursor of the last kernel message read, so that a
	// restart in the same boot goes on from there.
	Kernel string `json:"kernel,omitempty"`
}

// procRoot can point tests at a fake /proc: the boot id, the boot clock, and
// the owner and parent of the user's programs in other users' logins.
func procRoot() string {
	if r := os.Getenv("AZOR_TEST_PROC"); r != "" {
		return r
	}
	return "/proc"
}

func bootID() string { return readStr(procRoot() + "/sys/kernel/random/boot_id") }

// bootClock is CLOCK_BOOTTIME in seconds: unlike Go's monotonic clock, it
// keeps running while the computer is suspended.
func bootClock() float64 {
	f := strings.Fields(readStr(procRoot() + "/uptime"))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

func loadSession(dir string) (s runInfo, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, sessionFile))
	if err != nil || json.Unmarshal(b, &s) != nil || s.Boot == "" {
		return runInfo{}, false
	}
	return s, true
}

func saveSession(dir string, s runInfo) error {
	return writeAtomic(filepath.Join(dir, sessionFile), s)
}

// startEvents explains the time before this start. last is the newest
// stored sample, which may be newer than the saved session.
func startEvents(prev runInfo, known bool, boot string, now, last int64, gapAfter int64) (out []Record) {
	if known && prev.Boot == boot && prev.Last-now >= 3 { // the clock went back while Azor was stopped
		out = append(out, Record{T: now, Type: "event", Kind: "clock", Key: "stopped", Secs: prev.Last - now})
	}
	since := max(prev.Last, last)
	gap := int64(0)
	if since > 0 && now > since {
		gap = now - since
	}
	ev := func(kind string, secs int64) {
		out = append(out, Record{T: now, Type: "event", Kind: kind, Secs: secs})
	}
	stopped := func(secs int64) { // the cause of this gap is known
		out = append(out, Record{T: now, Type: "event", Kind: "gap", Key: "stopped", Secs: secs})
	}
	switch {
	case !known: // first start, or a version before sessions: cause unknown
		if gap > gapAfter {
			ev("gap", gap)
		}
	case prev.Boot != boot:
		if !prev.Stopped {
			// Nothing was written at the end of the last boot: power loss,
			// a hard reset, a freeze, or Azor stopped without a chance to
			// write. It is not proof of a crash.
			ev("unexpected_boot", 0)
		}
		ev("boot", gap)
	case !prev.Stopped:
		ev("interrupted", gap) // same boot, Azor ended without stopping
	case gap > gapAfter:
		stopped(gap) // Azor was stopped on purpose, e.g. at logout
	}
	ev("start", 0)
	return
}

// shuttingDown tells whether the whole system is going down.
func shuttingDown() bool { return managerStopping("--system") }

// sessionEnding tells whether the user's service manager is stopping: the
// user's last session ended (a logout), not only Azor.
func sessionEnding() bool { return managerStopping("--user") }

func managerStopping(which string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, _ := exec.CommandContext(ctx, "systemctl", which, "is-system-running").Output()
	return strings.TrimSpace(string(b)) == "stopping"
}

// sleepWatch compares three clocks once a sample: the boot clock counts a
// suspend, the monotonic clock does not, and the wall clock can be set.
type sleepWatch struct {
	origin time.Time // the zero of the monotonic readings
	last   clockRead
}

// clockRead is one look at the clocks: the boot clock (0 when unreadable),
// read between two looks at the monotonic and the wall clock, which bound
// when it was read.
type clockRead struct {
	boot                  time.Duration
	monoBefore, monoAfter time.Duration
	wallBefore, wallAfter time.Duration
}

func newSleepWatch() sleepWatch {
	w := sleepWatch{origin: time.Now()}
	w.last = w.look()
	return w
}

func (w *sleepWatch) look() clockRead { return lookClocks(w.origin, time.Now, bootClock) }

// lookClocks reads the boot clock between two looks at the others.
func lookClocks(origin time.Time, now func() time.Time, boot func() float64) (r clockRead) {
	t := now()
	r.monoBefore, r.wallBefore = t.Sub(origin), time.Duration(t.UnixNano())
	r.boot = time.Duration(boot() * float64(time.Second))
	t = now()
	r.monoAfter, r.wallAfter = t.Sub(origin), time.Duration(t.UnixNano())
	return
}

// read tells how long the computer was suspended, and how far the wall clock
// was set back (negative: forward), since the last call.
func (w *sleepWatch) read() (slept, step time.Duration) {
	r := w.look()
	slept, step = clockChanges(w.last, r)
	w.last = r
	return
}

// clockChanges compares two looks at the clocks: how long the computer was
// suspended between them, and how far the wall clock was set back (step > 0)
// or forward (step < 0). A suspend and a set back count from the first look's
// start to the second's end, a set forward from the first look's end to the
// second's start, so a stall between the reads can only make any of them
// smaller, never invent one. Under 3 s is left as timer jitter or a small
// correction.
func clockChanges(prev, cur clockRead) (slept, step time.Duration) {
	if prev.boot <= 0 || cur.boot <= 0 {
		return 0, 0
	}
	boot := cur.boot - prev.boot
	if slept = boot - (cur.monoAfter - prev.monoBefore); slept < 3*time.Second {
		slept = 0
	}
	if back := boot - (cur.wallAfter - prev.wallBefore); back >= 3*time.Second {
		step = back
	} else if ahead := (cur.wallBefore - prev.wallAfter) - boot; ahead >= 3*time.Second {
		step = -ahead
	}
	return
}

// clockEvent records a clock set back (step > 0) or forward.
func clockEvent(t int64, step time.Duration) Record {
	r := Record{T: t, Type: "event", Kind: "clock", Secs: int64(step.Round(time.Second).Seconds())}
	if r.Secs < 0 {
		r.Key, r.Secs = "forward", -r.Secs
	}
	return r
}

// setBack moves times kept by the wall clock back with it, so that what is
// timed from them keeps its real length; a negative d, for a clock set
// forward, moves them forward. A zero time (never) stays zero.
func setBack(d time.Duration, ts ...*time.Time) {
	for _, t := range ts {
		if !t.IsZero() {
			*t = t.Add(-d)
		}
	}
}

// setBackSecs does the same for times kept in Unix seconds.
func setBackSecs(secs int64, ts ...*int64) {
	for _, t := range ts {
		if *t != 0 {
			*t -= secs
		}
	}
}

// reportedUntil tells until when an earlier run reported program starts:
// what started before it is not news.
func reportedUntil(prev runInfo, known bool, boot string, now, last, lastAny int64) int64 {
	switch {
	case !known: // the first start: what runs already is not news
		return now
	case prev.Boot != boot: // a new boot: everything running started after the last run
		return 0
	}
	// An earlier run saw what started before this and reported what it
	// recorded; never past now, if the clock went back while Azor was stopped.
	return min(max(prev.Last, last, lastAny), now)
}

func fmtSecs(s int64) string {
	return (time.Duration(s) * time.Second).String()
}
