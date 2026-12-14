package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Kernel messages, Flatpak deployments, Bluetooth connections and the cause of
// a wake from suspend. Of a kernel message only its kind and the name of the
// program, driver or disk it is about are kept, never the message itself.

// kernelLog follows the kernel's messages in the journal from a cursor.
type kernelLog struct {
	cursor string // the last entry read
	since  int64  // without a cursor: from this time (0: from the start of the boot)
	// The previous boot's messages after its last cursor, read once: what
	// came just before a freeze or a hard reset.
	prevBoot, prevCursor string
	lastRead             int64      // when the last read succeeded
	floor                int64      // the end of the last run in this boot: where a lost cursor goes on from
	run                  journalRun // starts journalctl; tests replace it
}

// journalRun starts journalctl with args; stop ends it early.
type journalRun func(args []string) (out io.Reader, stop func(), wait func() error, err error)

// kernelReadMax bounds one read; what is left is read the next time.
const kernelReadMax = 2 << 20

func newKernelLog(cursor string, since int64) *kernelLog {
	return &kernelLog{cursor: cursor, since: since, run: runJournal}
}

func runJournal(args []string) (io.Reader, func(), func() error, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c := exec.CommandContext(ctx, "journalctl", args...)
	out, err := c.StdoutPipe()
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	if err := c.Start(); err != nil {
		cancel()
		return nil, nil, nil, err
	}
	return out, cancel, func() error { defer cancel(); return c.Wait() }, nil
}

// kernelEntry is one journal entry as journalctl prints it in JSON.
type kernelEntry struct {
	Cursor   string `json:"__CURSOR"`
	Realtime string `json:"__REALTIME_TIMESTAMP"`
	Priority string `json:"PRIORITY"`
	Message  any    `json:"MESSAGE"` // a message that is not UTF-8 comes as a list of bytes
}

var kernelFields = []string{"-q", "--no-pager", "-o", "json", "--output-fields=MESSAGE,PRIORITY"}

// read returns the events in the kernel messages since the last read, noticed
// at t. ok is false when the journal could not be read.
func (k *kernelLog) read(t int64) (out []Record, ok bool) {
	if k.prevBoot != "" { // once: whatever came after the last read of that boot
		args := append(append([]string{}, kernelFields...), "_TRANSPORT=kernel", "_BOOT_ID="+k.prevBoot, "--after-cursor="+k.prevCursor)
		var c kernelClasses
		k.scan(args, &c)
		out = c.events(t)
		k.prevBoot, k.prevCursor = "", ""
	}
	args := append([]string{"-k"}, kernelFields...)
	switch {
	case k.cursor != "":
		args = append(args, "--after-cursor="+k.cursor)
	case k.since > 0:
		args = append(args, fmt.Sprintf("--since=@%d", k.since))
	}
	var c kernelClasses
	last, ok := k.scan(args, &c)
	if last != "" {
		k.cursor, k.since = last, 0
	}
	if ok {
		k.lastRead = t
	} else if k.cursor != "" && last == "" {
		// A cursor journalctl cannot use (it exits with an error) would stop
		// every later read: go on by time from the last good read.
		from := k.lastRead
		if from == 0 {
			from = k.floor
		}
		if from == 0 {
			from = t - 60
		}
		k.cursor, k.since = "", from
	}
	return append(out, c.events(t)...), ok
}

// scan reads journalctl's output into c and returns the last cursor read.
// Past kernelReadMax it stops journalctl: the rest is read the next time.
func (k *kernelLog) scan(args []string, c *kernelClasses) (last string, ok bool) {
	r, stop, wait, err := k.run(args)
	if err != nil {
		return "", false
	}
	lr := &io.LimitedReader{R: r, N: kernelReadMax}
	dec := json.NewDecoder(lr)
	for {
		var e kernelEntry
		if dec.Decode(&e) != nil {
			break
		}
		if e.Cursor == "" {
			continue
		}
		last = e.Cursor
		msg, _ := e.Message.(string)
		at, _ := strconv.ParseInt(e.Realtime, 10, 64)
		prio, err := strconv.Atoi(e.Priority)
		if err != nil {
			prio = 6
		}
		c.add(msg, prio, at)
	}
	if lr.N <= 0 {
		stop() // the bound is reached: do not let it stream the rest
	} else {
		io.Copy(io.Discard, r)
	}
	err = wait()
	return last, err == nil || last != ""
}

// kernelClasses groups the messages of one read: one event per subject and kind.
type kernelClasses struct {
	order   []kernelHit
	idx     map[[2]string]int
	gpu     int    // the last GPU event, which a following process line names
	hitAt   int64  // when (µs) the last message of a known kind came
	hitFrom string // the driver that wrote it, if it says
	hitWhat string
}

type kernelHit struct {
	key, what string
	at        int64
	n         int
}

func (c *kernelClasses) put(key, what string, at int64) int {
	id := [2]string{key, what}
	if i, ok := c.idx[id]; ok {
		c.order[i].n++
		return i
	}
	c.idx[id] = len(c.order)
	c.order = append(c.order, kernelHit{key, what, at / 1e6, 1})
	return len(c.order) - 1
}

// add takes one message; at is the journal's time in µs.
func (c *kernelClasses) add(msg string, prio int, at int64) {
	if c.idx == nil {
		c.idx, c.gpu = map[[2]string]int{}, -1
	}
	key, what, gpu := classifyKernel(msg, prio)
	p := gpuProcess.FindStringSubmatch(msg)
	switch {
	case gpu: // some drivers name the process in the same message
		if p != nil {
			what += " (process " + kernelName(p[2]) + ")"
		}
		c.gpu = c.put(key, what, at)
		c.hit(msg, what, at)
	case p != nil: // a line that names the process of the GPU event before it
		if c.gpu >= 0 && !strings.Contains(c.order[c.gpu].what, "(process ") {
			c.order[c.gpu].what += " (process " + kernelName(p[2]) + ")"
		}
	case what == kernelOther:
		// The lines that follow a known message (registers, a call trace,
		// fault details) are errors too: not counted again. They carry no
		// driver name, or the same one; another driver's error still counts.
		from := driverOf(msg)
		if c.hitAt == 0 || at-c.hitAt > 2e6 || (from != "" && from != c.hitFrom) {
			c.put(key, what, at)
		}
	case key != "":
		// One incident can match twice (a "BUG:" line and its "Oops:"):
		// the same kernel bug within 2 s counts once.
		if !(key == "kernel" && what == c.hitWhat && c.hitAt != 0 && at-c.hitAt <= 2e6) {
			c.put(key, what, at)
		}
		c.hit(msg, what, at)
	}
}

func (c *kernelClasses) hit(msg, what string, at int64) {
	c.hitAt, c.hitFrom, c.hitWhat = at, driverOf(msg), what
}

// driverOf names the driver or subsystem a message starts with, or nothing.
func driverOf(msg string) string {
	if m := kDriver.FindStringSubmatch(msg); m != nil {
		return m[1] + m[2] + m[3] + m[4]
	}
	return ""
}

func (c *kernelClasses) events(t int64) (out []Record) {
	for _, h := range c.order {
		e := Record{T: t, Type: "event", Kind: "kernel", Key: h.key, New: h.what, Val: float64(h.at)}
		if h.n > 1 {
			e.Secs = int64(h.n) // how many times within this read
		}
		out = append(out, e)
	}
	return
}

// kernelOther is the kind of an error message of no known kind.
const kernelOther = "other error"

var (
	kSegfault = regexp.MustCompile(`^(.{1,64}?)\[\d+\]: segfault at `)
	kTrap     = regexp.MustCompile(`^traps: (.{1,64}?)\[\d+\] (general protection fault|trap [a-z0-9 ]{1,30}?) ip`)
	kOOM      = regexp.MustCompile(`^(Memory cgroup )?[Oo]ut of memory: Killed process \d+ \((.{1,64}?)\)`)
	kHung     = regexp.MustCompile(`^INFO: task (.{1,64}?):\d+ blocked( in I/O wait)?.{0,20}? for more than (\d+) seconds`)
	kSoftLock = regexp.MustCompile(`soft lockup - CPU#\d+ stuck for \d+s! \[(.{1,64}?):\d+\]`)
	kHardLock = regexp.MustCompile(`(?i)hard LOCKUP`)
	kRCU      = regexp.MustCompile(`^rcu: INFO: \w+ (self-)?detected stall`)
	kOops     = regexp.MustCompile(`^(Oops: |BUG: kernel NULL pointer|BUG: unable to handle|kernel BUG at |general protection fault, )`)
	// Older kernels: "WARNING: CPU: n PID: n at file:line func+0x/0x [mod]";
	// newer: "WARNING: file:line at func+0x/0x [mod], CPU#n: comm/pid".
	kWarning  = regexp.MustCompile(`^WARNING: .*?\b(\w[\w.]*)\+0x[0-9a-f]+/0x[0-9a-f]+(?: \[(\w+)\])?`)
	kGPU      = regexp.MustCompile(`^(amdgpu|radeon|i915|xe|nouveau|nvidia|NVRM)[ :]`)
	kRing     = regexp.MustCompile(`ring \S+ timeout`)
	kHubFault = regexp.MustCompile(`\[\w*hub\d*\] (?:retry )?page fault`)
	kXid      = regexp.MustCompile(`^NVRM: Xid \([^)]*\): (\d+)(?:, pid=\d+, name=(.{1,64}?),)?`)
	// A GPU fault or hang is followed by the process it was in.
	gpuProcess = regexp.MustCompile(`^(amdgpu|radeon)[ :].*?(?:[Pp]rocess(?: information: process)?|in process) (.{1,64}?) pid \d+`)
	// The block layer: "<kind> error, dev <disk>, sector ...".
	kIO    = regexp.MustCompile(`(?:^|: )(I/O|critical medium|critical target|critical nexus|critical space allocation|critical resource|recoverable transport|timeout|protection) error, dev ([\w-]{1,32}),`)
	kBufIO = regexp.MustCompile(`^Buffer I/O error on dev(?:ice)? ([\w-]{1,32}),`)
	// Devices whose errors are ordinary: an empty optical or floppy drive
	// probed, loop and RAM disks.
	kIOSkip  = regexp.MustCompile(`^(sr|fd|loop|zram|ram|nbd)\d+`)
	kNVMe    = regexp.MustCompile(`^nvme (nvme\d+): (I/O .*timeout|controller is down; will reset|Device not ready|Removing after probe failure)`)
	kATA     = regexp.MustCompile(`^ata(\d+)(?:\.\d+)?: (exception Emask|failed command|hard resetting link|SError|link is slow)`)
	kMCE     = regexp.MustCompile(`^mce: \[Hardware Error\]|Machine check events logged`)
	kHWErr   = regexp.MustCompile(`\[Hardware Error\]`)
	kThermal = regexp.MustCompile(`^CPU\d+: (Package|Core) temperature (?:is )?above threshold`)
	kUSBEnum = regexp.MustCompile(`^usb (\d+-[\d.]+): (device descriptor read/\w+, error|device not accepting address|unable to enumerate USB device|device descriptor read error)`)
	kUSBPort = regexp.MustCompile(`^usb (usb\d+-port\d+): (Cannot enable|over-current|disabled by hub)`)
	kUSBDead = regexp.MustCompile(`^xhci_hcd \S+ (xHCI host controller not responding|HC died|Host halt failed|xHCI host not responding)`)
	kBT      = regexp.MustCompile(`^Bluetooth: (hci\d+): (.*)`)
	kSound   = regexp.MustCompile(`^snd_hda_intel \S+ (azx_get_response timeout|No response from codec|spurious response)`)
	// A driver's message: "driver device: text" or "SUBSYSTEM: text".
	kDriver = regexp.MustCompile(`^(?:([a-z][a-z0-9_]{1,24}) [\w:.-]{1,40}: |([A-Za-z][A-Za-z0-9_]{1,24}): |(ACPI) |(BTRFS|EXT4-fs|XFS|F2FS-fs|bcachefs)[ (:])`)
	kMAC    = regexp.MustCompile(`(?i)[0-9a-f]{2}([:_-]?)[0-9a-f]{2}(?:[:_-]?[0-9a-f]{2}){4}`)
)

// kernelName keeps a program name readable and short; it comes from the
// kernel, which takes it from the program.
func kernelName(s string) string { return cleanTo(safeName(s), 40) }

// classifyKernel names a message's subject and what happened, or nothing for
// an ordinary message. gpu marks a GPU event that a process line may follow.
func classifyKernel(msg string, prio int) (key, what string, gpu bool) {
	if m := kSegfault.FindStringSubmatch(msg); m != nil {
		return kernelName(m[1]), "crashed (segfault)", false
	}
	if m := kTrap.FindStringSubmatch(msg); m != nil {
		return kernelName(m[1]), "crashed (" + m[2] + ")", false
	}
	if m := kOOM.FindStringSubmatch(msg); m != nil {
		if m[1] != "" {
			return kernelName(m[2]), "killed: its group's memory limit", false
		}
		return kernelName(m[2]), "killed: out of memory", false
	}
	if m := kHung.FindStringSubmatch(msg); m != nil {
		if m[2] != "" {
			return kernelName(m[1]), "hung in I/O wait over " + m[3] + "s", false
		}
		return kernelName(m[1]), "hung in the kernel over " + m[3] + "s", false
	}
	if m := kSoftLock.FindStringSubmatch(msg); m != nil {
		return "kernel", "CPU stuck (soft lockup) in " + kernelName(m[1]), false
	}
	if kHardLock.MatchString(msg) && prio <= 3 {
		return "kernel", "CPU stuck (hard lockup)", false
	}
	if kRCU.MatchString(msg) {
		return "kernel", "CPU stall (RCU)", false
	}
	if kOops.MatchString(msg) {
		return "kernel", "kernel bug (oops)", false
	}
	if m := kWarning.FindStringSubmatch(msg); m != nil {
		key = "kernel"
		if m[2] != "" {
			key = m[2]
		}
		fn, _, _ := strings.Cut(m[1], ".") // without a compiler suffix such as .isra.0 or .cold
		return key, "kernel warning in " + fn, false
	}
	if m := kXid.FindStringSubmatch(msg); m != nil {
		what = "GPU error (Xid " + m[1] + ")"
		if m[2] != "" {
			what += " (process " + kernelName(m[2]) + ")"
		}
		return "nvidia", what, false
	}
	if m := kGPU.FindStringSubmatch(msg); m != nil {
		drv := m[1]
		switch {
		case kRing.MatchString(msg) || strings.Contains(msg, "GPU HANG") || strings.Contains(msg, "GPU hang"):
			return drv, "GPU hang", true
		case strings.Contains(msg, "GPU reset begin") || strings.Contains(msg, "Resetting chip") || strings.Contains(msg, "Engine reset"):
			return drv, "GPU reset", true
		case strings.Contains(strings.ToLower(msg), "gpu reset") && strings.Contains(strings.ToLower(msg), "fail"),
			strings.Contains(msg, "GPU Recovery Failed"):
			return drv, "GPU reset failed", true
		case kHubFault.MatchString(msg):
			return drv, "GPU page fault", true
		}
	}
	if m := kIO.FindStringSubmatch(msg); m != nil {
		if kIOSkip.MatchString(m[2]) {
			return "", "", false
		}
		what = m[1] + " error"
		switch m[1] {
		case "I/O":
			what = "I/O error"
		case "critical medium":
			what = "medium error (unreadable sectors)"
		case "timeout":
			what = "I/O timeout"
		}
		return diskModel("", diskKey("", m[2])), what, false
	}
	if m := kBufIO.FindStringSubmatch(msg); m != nil {
		if kIOSkip.MatchString(m[1]) {
			return "", "", false
		}
		return diskModel("", diskKey("", m[1])), "I/O error", false
	}
	if m := kNVMe.FindStringSubmatch(msg); m != nil {
		what = "NVMe command timeout"
		switch {
		case strings.HasPrefix(m[2], "controller is down"):
			what = "NVMe controller reset"
		case strings.HasPrefix(m[2], "Device not ready"), strings.HasPrefix(m[2], "Removing"):
			what = "NVMe controller lost"
		}
		return diskModel("", m[1]), what, false
	}
	if m := kATA.FindStringSubmatch(msg); m != nil && prio <= 4 {
		return "SATA port " + m[1], "link error or reset", false
	}
	if kMCE.MatchString(msg) {
		return "CPU", "machine check (hardware error)", false
	}
	if kHWErr.MatchString(msg) && prio <= 3 {
		return "hardware", "hardware error reported by the firmware", false
	}
	if kThermal.MatchString(msg) {
		return "CPU", "clock lowered: too hot", false
	}
	if m := kUSBEnum.FindStringSubmatch(msg); m != nil {
		return "USB port " + m[1], "device did not start (enumeration error)", false
	}
	if m := kUSBPort.FindStringSubmatch(msg); m != nil {
		return "USB " + m[1], "port " + strings.ToLower(m[2]), false
	}
	if kUSBDead.MatchString(msg) {
		return "USB controller", "stopped responding", false
	}
	if m := kBT.FindStringSubmatch(msg); m != nil && prio <= 3 {
		l := strings.ToLower(m[2])
		switch {
		case strings.Contains(l, "hardware error"):
			what = "adapter hardware error"
		case strings.Contains(l, "timeout"), strings.Contains(l, "-110"):
			what = "adapter command timed out"
		case strings.Contains(l, "reset"):
			what = "adapter reset"
		default:
			what = "adapter error"
		}
		return "Bluetooth " + m[1], what, false
	}
	if m := kSound.FindStringSubmatch(msg); m != nil {
		return "sound card", "codec not responding", false
	}
	if prio <= 3 { // other errors: only the driver that reported them
		key = "kernel"
		if d := driverOf(msg); d != "" {
			key = d
		}
		if kMAC.MatchString(key) { // an interface named after its address
			key = "kernel"
		}
		return key, kernelOther, false
	}
	return "", "", false
}

// diskKey turns a partition or a path of a disk (sda1, nvme0n1p2,
// nvme0c1n1) into the disk; NVMe disks by their controller (nvme1), as in the
// controller's own messages. In nvmeXnY the X is the subsystem, which need not
// be the controller's number: the controller is read from sysfs. Other
// devices (dm-0, md0) stay as they are.
func diskKey(root, dev string) string {
	if m := nvmeDev.FindStringSubmatch(dev); m != nil {
		if m[3] != "" { // a path: cY is the controller
			return "nvme" + m[3]
		}
		if l, err := os.Readlink(root + "/sys/block/" + m[1] + "/device"); err == nil && nvmeCtrl.MatchString(filepath.Base(l)) {
			return filepath.Base(l)
		}
		return "nvme" + m[2]
	}
	if m := mmcDev.FindStringSubmatch(dev); m != nil {
		return m[1]
	}
	if m := scsiDev.FindStringSubmatch(dev); m != nil {
		return m[1]
	}
	return dev
}

var (
	nvmeDev  = regexp.MustCompile(`^((?:nvme(\d+))(?:c(\d+))?n\d+)(?:p\d+)?$`)
	nvmeCtrl = regexp.MustCompile(`^nvme\d+$`)
	mmcDev   = regexp.MustCompile(`^(mmcblk\d+)(?:p\d+)?$`)
	scsiDev  = regexp.MustCompile(`^((?:sd|vd|xvd|hd)[a-z]+)\d*$`)
)

// flatpaks returns, per installed Flatpak application and runtime, the
// deployed commit (shortened), from the deployment links; nothing is opened.
// User installations carry " (user)".
func flatpaks(root, home string) (map[string]string, bool) {
	out, found := map[string]string{}, false
	for _, base := range []struct{ dir, tag string }{{root + "/var/lib/flatpak", ""}, {home + "/.local/share/flatpak", " (user)"}} {
		if base.tag != "" && (home == "" || home == "/") {
			continue // no home
		}
		for _, kind := range []string{"app", "runtime"} {
			ids := dirNames(base.dir+"/"+kind, nil)
			if _, err := os.Stat(base.dir + "/" + kind); err == nil {
				found = true
			}
			for _, id := range ids {
				var arches []string
				for _, a := range dirNames(base.dir+"/"+kind+"/"+id, nil) {
					if a != "current" {
						arches = append(arches, a)
					}
				}
				for _, arch := range arches {
					for _, branch := range dirNames(base.dir+"/"+kind+"/"+id+"/"+arch, nil) {
						act, err := os.Readlink(base.dir + "/" + kind + "/" + id + "/" + arch + "/" + branch + "/active")
						if err != nil {
							continue
						}
						name := id
						if kind == "runtime" || branch != "stable" {
							name += "//" + branch
						}
						if len(arches) > 1 && arch != nativeArch() { // also built for another architecture
							name += " " + arch
						}
						if len(act) > 12 {
							act = act[:12]
						}
						out[cleanTo(name, 80)+base.tag] = cleanTo(act, 12)
					}
				}
			}
		}
	}
	return out, found
}

// bluetooth returns, per adapter, how many links it has, and the kernel's
// handles of the links: a new handle with the same count is a reconnect between
// two reads. A device has one link, and one more for each audio channel it
// opens (a headset's microphone, LE Audio); sysfs does not tell which is which.
// Which devices they are is not read: their names may be personal.
func bluetooth(root string) (counts, ids map[string]string) {
	n, hs := map[string]int{}, map[string][]string{}
	for _, e := range dirNames(root+"/sys/class/bluetooth", nil) {
		adapter, handle, conn := strings.Cut(e, ":")
		if !strings.HasPrefix(adapter, "hci") {
			continue
		}
		if !conn {
			if _, ok := n[adapter]; !ok {
				n[adapter] = 0
			}
			continue
		}
		n[adapter]++
		hs[adapter] = append(hs[adapter], handle)
	}
	counts, ids = map[string]string{}, map[string]string{}
	for a, c := range n {
		v := fmt.Sprintf("%d links", c)
		if c == 1 {
			v = "1 link"
		}
		if blocked(root, a) {
			v = "blocked"
		}
		counts[a] = v
		sort.Strings(hs[a])
		ids[a] = strings.Join(hs[a], ",")
	}
	return counts, ids
}

// blocked tells whether a radio switch (rfkill) turns the adapter off.
func blocked(root, adapter string) bool {
	d := root + "/sys/class/bluetooth/" + adapter + "/"
	for _, f := range dirNames(d, nil) {
		if strings.HasPrefix(f, "rfkill") && (readStr(d+f+"/soft") == "1" || readStr(d+f+"/hard") == "1") {
			return true
		}
	}
	return false
}

// btReconnects lists the adapters whose connection count stayed the same while
// their connection handles changed.
func btReconnects(oldCounts, oldIDs, counts, ids map[string]string) []string {
	var out []string
	for k, v := range ids {
		if o, ok := oldIDs[k]; ok && o != v && oldCounts[k] == counts[k] && v != "" && o != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// monoMillis is the monotonic clock in ms, which stands still during suspend,
// as the kernel's wakeup sources use it.
func monoMillis() int64 {
	var ts syscall.Timespec
	if _, _, e := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, 1, uintptr(unsafe.Pointer(&ts)), 0); e != 0 {
		return 0
	}
	return ts.Sec*1000 + ts.Nsec/1e6
}

// wakeReason tells what woke the computer from the suspend that just ended:
// the interrupt the kernel names, with its device, and the wakeup sources that
// became active from the last read before the suspend (monotonic ms, which
// stands still while suspended) until now. Those may include what started the
// suspend. Power supplies are left out: a wireless device's battery is named
// after the device's address.
func wakeReason(root string, since, now int64) string {
	var parts []string
	if irq := readStr(root + "/sys/power/pm_wakeup_irq"); irq != "" {
		if _, err := strconv.Atoi(irq); err == nil {
			p := "interrupt " + irq
			if d := irqName(readStr(root+"/proc/interrupts"), irq); d != "" {
				p += " (" + d + ")"
			}
			parts = append(parts, p)
		}
	}
	type src struct {
		name string
		at   int64
	}
	var ss []src
	for _, w := range dirNames(root+"/sys/class/wakeup", nil) {
		d := root + "/sys/class/wakeup/" + w
		at, ok := readNum(d + "/last_change_ms")
		if !ok || at <= 0 || int64(at) < since || int64(at) > now {
			continue
		}
		if n, ok := readNum(d + "/event_count"); !ok || n == 0 {
			continue
		}
		if sub, err := os.Readlink(d + "/device/subsystem"); err == nil && strings.HasSuffix(sub, "/power_supply") {
			continue
		}
		full := readStr(d + "/name")
		if kMAC.MatchString(full) {
			continue
		}
		name := cleanTo(safeName(full), 40)
		if name == "" {
			continue
		}
		ss = append(ss, src{name, int64(at)})
	}
	sort.Slice(ss, func(a, b int) bool { return ss[a].at > ss[b].at }) // the latest first
	var names []string
	for _, s := range ss[:min(len(ss), 4)] {
		names = append(names, s.name)
	}
	if len(names) > 0 {
		parts = append(parts, "wakeup sources active around the suspend: "+strings.Join(names, ", "))
	}
	return strings.Join(parts, "; ")
}

// irqName finds the device names of an interrupt in /proc/interrupts.
func irqName(text, irq string) string {
	for text != "" {
		var l string
		l, text, _ = strings.Cut(text, "\n")
		f := strings.Fields(l)
		if len(f) < 2 || f[0] != irq+":" {
			continue
		}
		// counts, then the controller, the line and trigger, then the devices
		i := 1
		for i < len(f) {
			if _, err := strconv.ParseUint(f[i], 10, 64); err != nil {
				break
			}
			i++
		}
		rest := f[i:]
		if len(rest) > 2 {
			rest = rest[2:]
		}
		return cleanTo(safeName(strings.Join(rest, " ")), 60)
	}
	return ""
}

// nativeArch is Flatpak's name of this computer's architecture.
func nativeArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "i386"
	}
	return runtime.GOARCH
}
