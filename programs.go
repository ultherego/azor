package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Programs: when the user's large programs start and end, so that a change
// at some moment (a monitor mode, a GPU setting, fan noise) can be set
// against what started or ended then; and, when a setting read every sample
// changes, which processes of any size started or ended just before (a game
// launch begins with a launcher's small process, and the game itself may
// come only after shaders or a launcher window). Only process names and
// times are kept, as in the process lists; command lines are never read.
//
// A large program is one process of this user that uses a lot of memory, or
// half a thread over a minute (one younger than a minute: 30 s of CPU since
// it started). Each process counts on its own: many unrelated programs share
// a name (python3, java), and a browser's or an editor's many middle-sized
// processes are not one large program. A name in watch.processes is followed
// as a whole instead: from its first process to its last, whatever their
// size or owner.
//
// Every sample the list of processes is read, and of the processes only the
// new and the young ones; every progFull seconds all of them. A start comes
// from the kernel, so it is exact. A process is noticed within a sample of
// becoming large (one older than progYoung, at the next full read), and its
// end within a sample.
//
// In a change's context, a name that also started in most of the minutes
// before (a script's polling loop) is routine: it is listed apart, so that
// it does not crowd out what started only then.

const (
	progCPU     = 50   // percent of one thread, over a minute
	progYoung   = 120  // seconds: processes this young are read every sample
	progFull    = 60   // seconds between reads of every process
	ctxWindow   = 20   // seconds before a setting change whose processes are named (more with a longer sample)
	ctxNames    = 40   // names listed of each kind at most, in the order of their time
	ctxLen      = 1024 // characters that ctxNames names (at most 15 each, with counts) fit in
	ctxLookback = 10   // minutes before a change looked at for routine names:
	ctxRoutine  = 6    // a name started in this many of them is routine
	maxNewReads = 256  // new processes read in one sample; more wait for the next
	progPause   = 10   // seconds between listings beyond which an end is not timed
)

var pageMB = float64(os.Getpagesize()) / (1 << 20)

type procInfo struct {
	pid     int
	name    string
	start   uint64 // clock ticks after boot
	cpu, mb float64
}

type progProc struct {
	name  string
	start uint64
}

type progName struct {
	pids  map[int]uint64 // pid -> start ticks, to tell a reused pid
	start int64
}

// procEntry is what is known of each process, to tell new ones and ends.
type procEntry struct {
	name  string
	start uint64 // clock ticks after boot
	ticks uint64 // CPU ticks at the last full read, if full
	skip  bool   // a kernel thread or a command Azor runs: never named
	full  bool   // read by a full read
	gen   uint32 // the last listing that had it
}

// procSpan is a process that started or ended lately.
type procSpan struct {
	name       string
	start, end int64  // unix seconds
	tick       uint64 // the start in clock ticks after boot: the order of starts
	pid        int    // the order of starts in one tick
}

type programs struct {
	root       string // "" in production, a fixture directory in tests
	uid        uint32
	self       int     // Azor's own pid
	bigMB      float64 // memory that makes a process large
	watch      map[string]bool
	knownUntil int64 // what started before this was already running while Azor recorded
	btime      int64 // boot time, unix seconds
	procs      map[int]progProc
	names      map[string]*progName
	baseT      int64 // the last full read
	lastRead   int64 // the last listing
	exact      bool  // the last listing came a sample after the one before: ends are timed
	window     int64 // seconds before a change whose processes are named
	pause      int64 // seconds between listings beyond which an end is not timed
	known      map[int]*procEntry
	ended      []procSpan         // ended in the last minute
	minutes    map[string][]int64 // the minutes (unix/60) a process of the name started in, for ctxLookback
	clockAt    int64              // when followClock last looked: once a sample
	gen        uint32
	buf        []byte
	ids        []string   // reused for each listing
	fresh      []int      // processes the last listing read for the first time
	capped     bool       // the last listing left new processes for the next
	ps         []procInfo // reused for each full read
}

// newPrograms: knownUntil is the last time an earlier run of Azor in this
// boot recorded, so that a restart of Azor does not report running programs
// as started again.
func newPrograms(root string, watch []string, knownUntil int64) *programs {
	g := &programs{root: root, uid: uint32(os.Getuid()), self: os.Getpid(), watch: map[string]bool{}, knownUntil: knownUntil,
		procs: map[int]progProc{}, names: map[string]*progName{}, known: map[int]*procEntry{}, minutes: map[string][]int64{},
		buf: make([]byte, 1024), window: ctxWindow, pause: progPause}
	for _, w := range watch {
		g.watch[w] = true
	}
	g.readBtime()
	g.bigMB = 1024
	for _, l := range strings.Split(readStr(root+"/proc/meminfo"), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.ParseFloat(f[1], 64)
			g.bigMB = max(g.bigMB, kb/1024*0.03) // on a large machine, 3% of the RAM
		}
	}
	return g
}

// setSample fits the timing to Azor's sample: with a longer one a change is
// noticed later, so its context reaches further back, and a listing one
// sample after the last is not a pause.
func (g *programs) setSample(d time.Duration) {
	s := int64(d / time.Second)
	g.window, g.pause = max(ctxWindow, 2*s), max(progPause, 2*s)
}

// readBtime reads the boot time; it moves when the clock is set.
func (g *programs) readBtime() {
	for _, l := range strings.Split(readStr(g.root+"/proc/stat"), "\n") {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			g.btime, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
}

// followClock reads the boot time again when the clock was set, since start
// times count from it.
func (g *programs) followClock(now int64) {
	if now == g.clockAt {
		return
	}
	g.clockAt = now
	f := strings.Fields(readStr(g.root + "/proc/uptime"))
	if len(f) == 0 {
		return
	}
	if up, err := strconv.ParseFloat(f[0], 64); err == nil {
		if d := float64(now) - up - float64(g.btime); d > 2 || d < -2 {
			old := g.btime
			g.readBtime()
			g.shift(g.btime - old)
		}
	}
}

// shift moves the times kept from before the clock was set by d, the change
// of the boot time, so that they compare with the times read after it.
func (g *programs) shift(d int64) {
	if d == 0 {
		return
	}
	for i := range g.ended {
		g.ended[i].start += d
		g.ended[i].end += d
	}
	for _, ms := range g.minutes {
		for i := range ms {
			ms[i] += d / 60
		}
	}
	for _, n := range g.names {
		n.start += d
	}
	g.knownUntil += d
	g.baseT += d
	g.lastRead += d
}

func (g *programs) unix(ticks uint64) int64 { return g.btime + int64(ticks/100) }

func (g *programs) mine(pid int) bool {
	i, err := os.Stat(g.root + "/proc/" + strconv.Itoa(pid))
	if err != nil {
		return false
	}
	st, ok := i.Sys().(*syscall.Stat_t)
	return ok && st.Uid == g.uid
}

func (g *programs) event(name, what string, start, now int64) Record {
	r := Record{T: now, Type: "event", Kind: "program", Key: clean(name), New: what, Val: float64(start)}
	if what == "ended" {
		r.Secs = max(0, now-start)
	}
	return r
}

func sortProgEvents(es []Record) {
	sort.SliceStable(es, func(a, b int) bool {
		if es[a].Key != es[b].Key {
			return es[a].Key < es[b].Key
		}
		return es[a].Val < es[b].Val
	})
}

// parentOf is the parent's pid in a /proc/PID/stat line.
func parentOf(line string) int {
	if i := strings.LastIndexByte(line, ')'); i >= 0 {
		if f := strings.Fields(line[i+1:]); len(f) > 1 {
			if p, err := strconv.Atoi(f[1]); err == nil {
				return p
			}
		}
	}
	return -1
}

// see reads one process and updates what is known of it. It returns false
// for a process that is gone, a kernel thread or a zombie; the CPU it gives
// is the share since the process started, over at least a minute.
func (g *programs) see(id string, pid int, now int64) (procInfo, uint64, bool) {
	line := readProc(g.root+"/proc/"+id+"/stat", g.buf)
	name, start, ticks, rss, ok := parseProcStat(line)
	st, err := strconv.ParseUint(start, 10, 64)
	if !ok || err != nil {
		if g.known[pid] == nil { // gone, or another user's that cannot be read: not tried every sample
			g.known[pid] = &procEntry{skip: true, gen: g.gen}
		}
		return procInfo{}, 0, false
	}
	e := g.known[pid]
	if e != nil && e.start != st { // the pid was taken by a new process
		g.gone(pid, e, now)
		e = nil
	}
	if e == nil {
		e = &procEntry{start: st, skip: rss <= 0 || pid == g.self || parentOf(line) == g.self}
		g.known[pid] = e
		g.fresh = append(g.fresh, pid)
	}
	e.gen = g.gen
	if rss <= 0 {
		if !e.skip { // it has ended and waits for its parent to collect it
			g.gone(pid, e, now)
			e.skip = true
		}
		return procInfo{}, 0, false
	}
	if t := g.unix(st); !e.skip && e.name != name && t >= now-g.window-(ctxLookback+1)*60 {
		g.startedIn(name, t/60) // also under a name taken later, by running another program
	}
	e.name = name
	cpu := float64(ticks) / float64(max(now-g.unix(st), 60)) // 100 ticks/s = percent
	return procInfo{pid: pid, name: name, start: st, cpu: cpu, mb: rss * pageMB}, ticks, true
}

// startMinutes copies the minutes processes of each name started in, to be
// saved with the session.
func (g *programs) startMinutes() map[string][]int64 {
	out := make(map[string][]int64, len(g.minutes))
	for name, ms := range g.minutes {
		out[name] = append([]int64(nil), ms...)
	}
	return out
}

// restoreMinutes takes back the minutes an earlier run of Azor in this boot
// saved, those still within the look back for routine names.
func (g *programs) restoreMinutes(saved map[string][]int64, now int64) {
	oldest := (now-g.window)/60 - ctxLookback
	for name, ms := range saved {
		for _, m := range ms {
			if m >= oldest && m <= now/60 { // not past now, if the clock went back meanwhile
				g.startedIn(name, m)
			}
		}
	}
}

func (g *programs) startedIn(name string, minute int64) {
	ms := g.minutes[name]
	for _, m := range ms {
		if m == minute {
			return
		}
	}
	g.minutes[name] = append(ms, minute)
}

// gone keeps a process that ended for the context, when the end is known to
// the sample: not after a suspend or a pause, which would date it later.
func (g *programs) gone(pid int, e *procEntry, now int64) {
	if !e.skip && g.exact {
		g.ended = append(g.ended, procSpan{name: e.name, start: g.unix(e.start), end: now, tick: e.start, pid: pid})
	}
}

// forget ends the processes the last listing did not have, and drops ends
// older than a minute.
func (g *programs) forget(now int64) {
	for pid, e := range g.known {
		if e.gen != g.gen {
			g.gone(pid, e, now)
			delete(g.known, pid)
		}
	}
	keep, from := g.ended[:0], now-max(60, g.window)
	for _, e := range g.ended {
		if e.end >= from && e.end <= now {
			keep = append(keep, e)
		}
	}
	g.ended = keep
	oldest := (now-g.window)/60 - ctxLookback
	for name, ms := range g.minutes {
		kept := ms[:0]
		for _, m := range ms {
			if m >= oldest {
				kept = append(kept, m)
			}
		}
		if len(kept) == 0 {
			delete(g.minutes, name)
		} else {
			g.minutes[name] = kept
		}
	}
}

// tick runs every sample: it lists the processes and reads only the new and
// the young ones, or all of them every progFull seconds.
func (g *programs) tick(now int64) []Record {
	if g.baseT == 0 || now-g.baseT >= progFull || now < g.baseT {
		return g.scan(now)
	}
	g.listed(now)
	var ps []procInfo
	reads := 0
	g.ids = procIDs(g.root, g.ids)
	for _, id := range g.ids {
		pid, err := strconv.Atoi(id)
		if err != nil {
			continue
		}
		if e := g.known[pid]; e != nil {
			e.gen = g.gen
			if e.skip || g.unix(e.start) < now-progYoung {
				continue // older: read at the next full read
			}
		} else if reads++; reads > maxNewReads {
			g.capped = true
			continue // many new processes at once: the next sample reads the rest
		}
		if p, _, ok := g.see(id, pid, now); ok {
			ps = append(ps, p)
		}
	}
	g.forget(now)
	return g.update(now, ps, false)
}

func (g *programs) listed(now int64) {
	g.gen++
	g.fresh, g.capped = g.fresh[:0], false
	g.followClock(now) // first: the last listing's time moves with a clock set
	g.exact = g.lastRead > 0 && now >= g.lastRead && now-g.lastRead <= g.pause
	g.lastRead = now
}

// scan reads every process. CPU is measured over the minute since the last
// full read; a process younger than that counts its CPU since it started.
func (g *programs) scan(now int64) []Record {
	g.listed(now)
	g.ids, g.ps = procIDs(g.root, g.ids), g.ps[:0]
	for _, id := range g.ids {
		pid, err := strconv.Atoi(id)
		if err != nil {
			continue
		}
		p, ticks, ok := g.see(id, pid, now)
		if !ok {
			continue
		}
		e := g.known[pid] // see has just set it
		if e.full && ticks >= e.ticks && now > g.baseT {
			p.cpu = float64(ticks-e.ticks) / float64(now-g.baseT)
		}
		e.ticks, e.full = ticks, true
		g.ps = append(g.ps, p)
	}
	g.baseT = now
	g.forget(now)
	return g.update(now, g.ps, true)
}

// update takes processes just read: what has become large, or a watched name
// that appeared, is reported as started (once). With every process (full),
// what is no longer there is reported as ended, in case a sample did not see
// it first.
func (g *programs) update(now int64, ps []procInfo, full bool) (out []Record) {
	var watched map[string][]procInfo
	for _, p := range ps {
		if g.watch[p.name] {
			if watched == nil {
				watched = map[string][]procInfo{}
			}
			watched[p.name] = append(watched[p.name], p)
			continue
		}
		if f, ok := g.procs[p.pid]; ok && f.start == p.start {
			continue // followed already
		}
		if p.cpu < progCPU && p.mb < g.bigMB || !g.mine(p.pid) {
			continue
		}
		g.procs[p.pid] = progProc{p.name, p.start}
		if t := g.unix(p.start); t > g.knownUntil {
			out = append(out, g.event(p.name, "started", t, now))
		}
	}
	for name, ws := range watched {
		n := g.names[name]
		if n == nil {
			earliest := ws[0].start
			for _, p := range ws {
				earliest = min(earliest, p.start)
			}
			n = &progName{start: g.unix(earliest), pids: map[int]uint64{}}
			g.names[name] = n
			if n.start > g.knownUntil {
				out = append(out, g.event(name, "started", n.start, now))
			}
		} else if full {
			n.pids = map[int]uint64{}
		}
		for _, p := range ws {
			n.pids[p.pid] = p.start
		}
	}
	if full {
		for pid, f := range g.procs {
			if e := g.known[pid]; e == nil || e.start != f.start || e.gen != g.gen || e.skip { // gone or ended (a zombie)
				delete(g.procs, pid)
				out = append(out, g.event(f.name, "ended", g.unix(f.start), now))
			}
		}
		for name, n := range g.names {
			if len(watched[name]) == 0 {
				delete(g.names, name)
				out = append(out, g.event(name, "ended", n.start, now))
			}
		}
	}
	sortProgEvents(out)
	return
}

// context names the processes of any size and owner that started or ended in
// the ctxWindow seconds before now, when a setting has just changed: the
// change is often their doing, or that of a program they belong to. Routine
// names, which started in most of the minutes before as well, are apart.
func (g *programs) context(now int64) Record {
	from := now - g.window
	routine := map[string]bool{}
	isRoutine := func(name string) bool {
		r, ok := routine[name]
		if !ok {
			n, last := 0, from/60
			for _, m := range g.minutes[name] {
				if m >= last-ctxLookback && m < last {
					n++
				}
			}
			r = n >= ctxRoutine
			routine[name] = r
		}
		return r
	}
	var started, ended, usual []procSpan
	add := func(to *[]procSpan, p procSpan) {
		if isRoutine(p.name) {
			usual = append(usual, p)
		} else {
			*to = append(*to, p)
		}
	}
	for pid, e := range g.known {
		if t := g.unix(e.start); !e.skip && e.name != "" && t >= from && t <= now {
			add(&started, procSpan{name: e.name, start: t, tick: e.start, pid: pid})
		}
	}
	for _, e := range g.ended {
		if e.start >= from && e.start <= now {
			add(&started, e)
		}
		if e.end >= from && e.end <= now {
			add(&ended, e)
		}
	}
	return Record{T: now, Type: "event", Kind: "context", Key: "before", New: nameList(started, startedBefore, true),
		Old: nameList(ended, endedBefore, true), Routine: nameList(usual, nil, false), Secs: g.window}
}

// startedBefore orders processes by their start: in one clock tick (10 ms)
// by pid, so a launcher comes before what it starts.
func startedBefore(a, b procSpan) bool { return a.tick < b.tick || a.tick == b.tick && a.pid < b.pid }

// endedBefore orders processes by their end, and those that ended in one
// sample by their start.
func endedBefore(a, b procSpan) bool { return a.end < b.end || a.end == b.end && startedBefore(a, b) }

// nameList lists the names, with how many processes had each name when
// counted. With an order (less), each name stands where its latest process
// does, so the last names are the closest to the change, and past ctxNames
// the earliest are counted, not named. Without one the names go
// alphabetically, and the rest are counted at the end.
func nameList(ps []procSpan, less func(a, b procSpan) bool, counted bool) string {
	count, last := map[string]int{}, map[string]procSpan{}
	for _, p := range ps {
		n := clean(p.name)
		if c := count[n]; c == 0 || less != nil && less(last[n], p) {
			last[n] = p
		}
		count[n]++
	}
	names := make([]string, 0, len(count))
	for n := range count {
		names = append(names, n)
	}
	sort.Slice(names, func(a, b int) bool {
		if x, y := last[names[a]], last[names[b]]; less != nil {
			if less(x, y) {
				return true
			}
			if less(y, x) {
				return false
			}
		}
		return names[a] < names[b]
	})
	var parts []string
	more := ""
	if n := len(names) - ctxNames; n > 0 && less != nil {
		parts, names = append(parts, fmt.Sprintf("+%d earlier", n)), names[n:]
	} else if n > 0 {
		more, names = fmt.Sprintf("+%d more", n), names[:ctxNames]
	}
	for _, n := range names {
		if counted && count[n] > 1 {
			n += fmt.Sprintf(" (%d)", count[n])
		}
		parts = append(parts, n)
	}
	if more != "" {
		parts = append(parts, more)
	}
	return strings.Join(parts, ", ")
}

// running tells whether a process still lives with the same start, and is
// not a zombie (no memory left).
func (g *programs) running(pid int, start uint64) bool {
	_, s, _, rss, ok := parseProcStat(readStr(g.root + "/proc/" + strconv.Itoa(pid) + "/stat"))
	v, err := strconv.ParseUint(s, 10, 64)
	return ok && err == nil && v == start && rss > 0
}

// alive runs every sample: one small read per followed process, and per
// watched name while one of its known processes lives. When a watched name
// has none left, its processes are looked for again, as new ones of the same
// name may have started since the last scan.
func (g *programs) alive(now int64) (out []Record) {
	if len(g.procs) > 0 || len(g.names) > 0 {
		g.followClock(now) // what ends now is timed from a boot time read after a clock set
	}
	for pid, f := range g.procs {
		if !g.running(pid, f.start) {
			delete(g.procs, pid)
			out = append(out, g.event(f.name, "ended", g.unix(f.start), now))
		}
	}
	var gone []string
	for name, n := range g.names {
		live := false
		for pid, start := range n.pids {
			if g.running(pid, start) {
				live = true
				break
			}
			delete(n.pids, pid) // ended: not read again
		}
		if !live {
			gone = append(gone, name)
		}
	}
	if len(gone) > 0 {
		found := g.find(gone)
		for _, name := range gone {
			if pids := found[name]; len(pids) > 0 {
				g.names[name].pids = pids
				continue
			}
			n := g.names[name]
			delete(g.names, name)
			out = append(out, g.event(name, "ended", n.start, now))
		}
	}
	sortProgEvents(out)
	return
}

// find lists the live processes with these names (a full walk of /proc).
func (g *programs) find(names []string) map[string]map[int]uint64 {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	out := map[string]map[int]uint64{}
	buf := make([]byte, 1024)
	for _, f := range procStats(g.root) {
		name, start, _, rss, ok := parseProcStat(readProc(f, buf))
		if !ok || !want[name] || rss <= 0 {
			continue
		}
		pid, err1 := strconv.Atoi(filepath.Base(filepath.Dir(f)))
		s, err2 := strconv.ParseUint(start, 10, 64)
		if err1 == nil && err2 == nil {
			if out[name] == nil {
				out[name] = map[int]uint64{}
			}
			out[name][pid] = s
		}
	}
	return out
}
