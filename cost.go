package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// costHours is how many hours of its own use `azor status` lists.
const costHours = 8

// daemonPID finds the daemon that records into dir by its lock there, 0 when
// none runs. Only the file number is compared, as some filesystems (btrfs)
// report another device number to programs than the kernel lists; the name
// guards against the same number on another filesystem.
func daemonPID(root, dir string) int {
	var st syscall.Stat_t
	if syscall.Stat(filepath.Join(dir, "lock"), &st) != nil {
		return 0
	}
	file := ":" + strconv.FormatUint(st.Ino, 10)
	for key, pid := range lockHolders(readStr(root + "/proc/locks")) {
		if !strings.HasSuffix(key, file) {
			continue
		}
		if name, _, _, _, ok := parseProcStat(readStr(root + "/proc/" + strconv.Itoa(pid) + "/stat")); ok && name == "azor" {
			return pid
		}
	}
	return 0
}

// cpuWithChildren is the CPU time of a process and of the programs it ran and
// waited for, and when it started, both in seconds (since boot for the start).
func cpuWithChildren(stat string) (used, start float64, ok bool) {
	i := strings.LastIndexByte(stat, ')')
	f := strings.Fields(stat[i+1:])
	if i < 0 || len(f) < 22 {
		return
	}
	for _, x := range f[11:15] { // utime, stime, cutime, cstime
		v, err := strconv.ParseFloat(x, 64)
		if err != nil {
			return 0, 0, false
		}
		used += v / 100
	}
	start, err := strconv.ParseFloat(f[19], 64)
	return used, start / 100, err == nil
}

// statusMB reads one "Name:  N kB" line of /proc/PID/status.
func statusMB(text, key string) float64 {
	for _, l := range strings.Split(text, "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[0] == key+":" {
			v, _ := strconv.ParseFloat(f[1], 64)
			return v / 1024
		}
	}
	return 0
}

// daemonCost describes what the running daemon used since it started.
func daemonCost(root string, pid int) string {
	dir := root + "/proc/" + strconv.Itoa(pid)
	used, start, ok := cpuWithChildren(readStr(dir + "/stat"))
	up, _, _ := strings.Cut(readStr(root+"/proc/uptime"), " ")
	now, err := strconv.ParseFloat(up, 64)
	if !ok || err != nil || now <= start {
		return ""
	}
	mem := readStr(dir + "/status")
	return fmt.Sprintf("CPU %.2f%% of one thread on average since the daemon started %s ago, memory %.1f MB now, %.1f MB at most",
		used/(now-start)*100, time.Duration(now-start)*time.Second, statusMB(mem, "VmRSS"), statusMB(mem, "VmHWM"))
}

type costHour struct {
	from           time.Time
	lists, n       int // lists of services, and those that hold Azor
	cpu, mb, maxMB float64
}

// hourlyCost sums up the recorded use of the service called name by hour.
func hourlyCost(dir, name string, now time.Time) (out []costHour, err error) {
	from := now.Add(-(costHours - 1) * time.Hour)
	from = from.Add(-time.Duration(from.Minute())*time.Minute - time.Duration(from.Second())*time.Second)
	err = load(dir, from, now, func(r Record) {
		if r.Type != "procs" || len(r.Services) == 0 {
			return // the desktop's parts are records of their own
		}
		t := time.Unix(r.T, 0)
		h := t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second)
		if len(out) == 0 || !out[len(out)-1].from.Equal(h) {
			out = append(out, costHour{from: h})
		}
		c := &out[len(out)-1]
		c.lists++
		for _, p := range r.Services {
			if p.Name == name {
				c.n++
				c.cpu += p.CPU
				c.mb += p.MB
				c.maxMB = max(c.maxMB, p.MB)
			}
		}
	})
	return
}

// ownCost prints what Azor itself uses: the daemon now, and its service by hour.
func ownCost(w io.Writer, dir string, now time.Time) error {
	name := "azor"
	if pid := daemonPID("", dir); pid > 0 {
		if s := daemonCost("", pid); s != "" {
			fmt.Fprintln(w, "cost:", s)
		}
		if u := filepath.Base(readStr("/proc/" + strconv.Itoa(pid) + "/cgroup")); strings.HasSuffix(u, ".service") {
			name = unitLabel(u)
		}
	}
	hours, err := hourlyCost(dir, name, now)
	title := "cost per hour, whole service with the programs it runs:"
	for _, c := range hours {
		// A list holds only the largest services and those that stand out: an
		// hour in which Azor was mostly left out would show only its peaks.
		if c.n*2 < c.lists || c.n == 0 {
			continue
		}
		if title != "" {
			fmt.Fprintln(w, title)
			title = ""
		}
		n := float64(c.n)
		fmt.Fprintf(w, "  %s  CPU %.2f%%  memory %.1f MB, at most %.1f MB  (readings: %d)\n", c.from.Format("01-02 15:04"), c.cpu/n, c.mb/n, c.maxMB, c.n)
	}
	return err
}
