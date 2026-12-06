package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Programs: when the user's large programs start and end, so that a change
// at some moment (a monitor mode, a GPU setting, fan noise) can be set
// against what started or ended then. Only the process name and times are
// kept, as in the process lists; command lines are never read.
//
// A large program is one process of this user that used half a thread over
// a process scan, or a lot of memory. Each process counts on its own: many
// unrelated programs share a name (python3, java), and a browser's or an
// editor's many middle-sized processes are not one large program. A name in
// watch.processes is followed as a whole instead: from its first process to
// its last, whatever their size or owner. A start comes from the kernel, so
// it is exact although it is noticed at a scan; an end is noticed within a
// sample.

const progCPU = 50 // percent of one thread, over one process scan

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

type programs struct {
	root       string // "" in production, a fixture directory in tests
	uid        uint32
	bigMB      float64 // memory that makes a process large
	watch      map[string]bool
	knownUntil int64 // what started before this was already running while Azor recorded
	btime      int64 // boot time, unix seconds
	procs      map[int]progProc
	names      map[string]*progName
}

// newPrograms: knownUntil is the last time an earlier run of Azor in this
// boot recorded, so that a restart of Azor does not report running programs
// as started again.
func newPrograms(root string, watch []string, knownUntil int64) *programs {
	g := &programs{root: root, uid: uint32(os.Getuid()), watch: map[string]bool{}, knownUntil: knownUntil,
		procs: map[int]progProc{}, names: map[string]*progName{}}
	for _, w := range watch {
		g.watch[w] = true
	}
	for _, l := range strings.Split(readStr(root+"/proc/stat"), "\n") {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			g.btime, _ = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		}
	}
	g.bigMB = 1024
	for _, l := range strings.Split(readStr(root+"/proc/meminfo"), "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.ParseFloat(f[1], 64)
			g.bigMB = max(g.bigMB, kb/1024*0.03) // on a large machine, 3% of the RAM
		}
	}
	return g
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

// update takes one process scan: what has become large, or a watched name
// that appeared, is reported as started (once); what the scan no longer has
// as ended, in case a sample did not see it first.
func (g *programs) update(now int64, ps []procInfo) (out []Record) {
	live := make(map[int]uint64, len(ps))
	watched := map[string][]procInfo{}
	for _, p := range ps {
		live[p.pid] = p.start
		if g.watch[p.name] {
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
			n = &progName{start: g.unix(earliest)}
			g.names[name] = n
			if n.start > g.knownUntil {
				out = append(out, g.event(name, "started", n.start, now))
			}
		}
		n.pids = map[int]uint64{}
		for _, p := range ws {
			n.pids[p.pid] = p.start
		}
	}
	for pid, f := range g.procs {
		if s, ok := live[pid]; !ok || s != f.start {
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
	sortProgEvents(out)
	return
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
	files, _ := filepath.Glob(g.root + "/proc/[0-9]*/stat")
	for _, f := range files {
		name, start, _, rss, ok := parseProcStat(readStr(f))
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
