package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Messages are invented in the kernel's formats; names and numbers are made up.
func TestClassifyKernel(t *testing.T) {
	for _, c := range []struct {
		msg        string
		prio       int
		key, what  string
		gpu        bool
		mustNotKey string
	}{
		{"toolbox[4321]: segfault at 10 ip 00007f0000001234 sp 00007ffd00000000 error 4 in libdemo.so[7f0000000000+2000]", 6, "toolbox", "crashed (segfault)", false, ""},
		{"traps: worker-x[77] general protection fault ip:5555 sp:7ffe error:0 in demo[5555+1000]", 6, "worker-x", "crashed (general protection fault)", false, ""},
		{"traps: calc[78] trap invalid opcode ip:5555 sp:7ffe error:0 in calc[5555+1000]", 6, "calc", "crashed (trap invalid opcode)", false, ""},
		{"Out of memory: Killed process 991 (bigapp) total-vm:100kB, anon-rss:50kB", 3, "bigapp", "killed: out of memory", false, ""},
		{"Memory cgroup out of memory: Killed process 992 (limited) total-vm:100kB", 3, "limited", "killed: its group's memory limit", false, ""},
		{"INFO: task syncer:120 blocked for more than 122 seconds.", 3, "syncer", "hung in the kernel over 122s", false, ""},
		{"watchdog: BUG: soft lockup - CPU#3 stuck for 23s! [spinner:555]", 0, "kernel", "CPU stuck (soft lockup) in spinner", false, ""},
		{"rcu: INFO: rcu_preempt self-detected stall on CPU", 3, "kernel", "CPU stall (RCU)", false, ""},
		{"BUG: kernel NULL pointer dereference, address: 0000000000000008", 1, "kernel", "kernel bug (oops)", false, ""},
		{"WARNING: CPU: 2 PID: 300 at drivers/demo/core.c:42 demo_commit+0x1a/0x40 [demodrv]", 4, "demodrv", "kernel warning in demo_commit", false, ""},
		{"amdgpu 0000:0a:00.0: [drm] *ERROR* ring gfx_0.0.0 timeout, signaled seq=10, emitted seq=12", 3, "amdgpu", "GPU hang", true, ""},
		{"amdgpu 0000:0a:00.0: amdgpu: GPU reset begin!", 4, "amdgpu", "GPU reset", true, ""},
		{"amdgpu 0000:0a:00.0: amdgpu: [gfxhub] page fault (src_id:0 ring:24 vmid:3 pasid:32770)", 3, "amdgpu", "GPU page fault", true, ""},
		{"i915 0000:00:02.0: [drm] GPU HANG: ecode 12:1:85dffffb, in demo [999]", 3, "i915", "GPU hang", true, ""},
		{"NVRM: Xid (PCI:0000:01:00): 79, pid=1234, name=render, GPU has fallen off the bus.", 3, "nvidia", "GPU error (Xid 79) (process render)", false, ""},
		{"I/O error, dev sdq, sector 2048 op 0x0:(READ) flags 0x0 phys_seg 1 prio class 2", 3, "sdq", "I/O error", false, ""},
		{"Buffer I/O error on dev nvme7n1p3, logical block 9, async page read", 3, "nvme7", "I/O error", false, ""},
		{"critical medium error, dev sdq, sector 4096 op 0x0:(READ) flags 0x0", 3, "sdq", "medium error (unreadable sectors)", false, ""},
		{"blk_update_request: I/O error, dev sdq, sector 2048", 3, "sdq", "I/O error", false, ""},
		{"I/O error, dev sr3, sector 0 op 0x0:(READ) flags 0x80700", 3, "", "", false, ""},
		{"I/O error, dev loop9, sector 8 op 0x0:(READ)", 3, "", "", false, ""},
		{"WARNING: drivers/demo/core.c:42 at demo_commit+0x1a/0x40 [demodrv], CPU#2: worker/300", 4, "demodrv", "kernel warning in demo_commit", false, ""},
		{"WARNING: kernel/demo.c:7 at plain_func+0x5/0x9, CPU#0: swapper/0", 4, "kernel", "kernel warning in plain_func", false, ""},
		{"CPU5: Package temperature is above threshold, cpu clock is throttled (total events = 1)", 2, "CPU", "clock lowered: too hot", false, ""},
		{"INFO: task syncer:120 blocked in I/O wait for more than 122 seconds.", 3, "syncer", "hung in I/O wait over 122s", false, ""},
		{"traps: dbg[79] trap int3 ip:5555 sp:7ffe error:0 in dbg[5555+1000]", 6, "dbg", "crashed (trap int3)", false, ""},
		{"enx0a1b2c3d4e5f: something failed", 3, "kernel", "other error", false, ""},
		{"ACPI BIOS Error (bug): Could not resolve symbol [\\_SB.DEMO], AE_NOT_FOUND", 3, "ACPI", "other error", false, ""},
		{"Failed to do something early at boot", 3, "kernel", "other error", false, ""},
		{"nvme nvme7: I/O tag 12 (100c) opcode 0x2 (I/O Cmd) QID 4 timeout, aborting", 4, "nvme7", "NVMe command timeout", false, ""},
		{"I/O error, dev nvme7c3n1, sector 1 op 0x0:(READ)", 3, "nvme3", "I/O error", false, ""},
		{"WARNING: drivers/demo/dc.c:9 at dc_commit.isra.0+0x1a/0x40 [demodrv], CPU#1: worker/3", 4, "demodrv", "kernel warning in dc_commit", false, ""},
		{"BTRFS error (device dm-9): bdev /dev/dm-9 errs: wr 1, rd 0", 3, "BTRFS", "other error", false, ""},
		{"nvme nvme7: controller is down; will reset: CSTS=0xffffffff", 4, "nvme7", "NVMe controller reset", false, ""},
		{"ata9.00: exception Emask 0x0 SAct 0x0 SErr 0x0 action 0x6 frozen", 3, "SATA port 9", "link error or reset", false, ""},
		{"mce: [Hardware Error]: Machine check events logged", 2, "CPU", "machine check (hardware error)", false, ""},
		{"CPU5: Package temperature above threshold, cpu clock throttled", 2, "CPU", "clock lowered: too hot", false, ""},
		{"usb 7-2.1: device descriptor read/64, error -71", 3, "USB port 7-2.1", "device did not start (enumeration error)", false, ""},
		{"usb usb7-port2: Cannot enable. Maybe the USB cable is bad?", 3, "USB usb7-port2", "port cannot enable", false, ""},
		{"xhci_hcd 0000:0b:00.3: xHCI host controller not responding, assume dead", 3, "USB controller", "stopped responding", false, ""},
		{"Bluetooth: hci4: command 0x0c03 tx timeout", 3, "Bluetooth hci4", "adapter command timed out", false, ""},
		{"Bluetooth: hci4: Hardware error 0x0c", 3, "Bluetooth hci4", "adapter hardware error", false, ""},
		{"snd_hda_intel 0000:0b:00.4: azx_get_response timeout, switching to polling mode", 3, "sound card", "codec not responding", false, ""},
		{"demodrv 0000:05:00.0: something private /home/someone/file went wrong", 3, "demodrv", "other error", false, "someone"},
		{"[FIREWALL BLOCK] IN=eth9 SRC=192.0.2.1", 4, "", "", false, ""},
		{"Bluetooth: hci4: some info", 6, "", "", false, ""},
		{"usb 7-2: new high-speed USB device number 9 using xhci_hcd", 6, "", "", false, ""},
	} {
		key, what, gpu := classifyKernel(c.msg, c.prio)
		// disks are named by model when one is known; the fixtures have none
		if strings.Contains(c.key, "sd") || strings.Contains(c.key, "nvme") {
			key = strings.TrimSpace(strings.SplitN(key, " (", 2)[0])
		}
		if key != c.key || what != c.what || gpu != c.gpu {
			t.Errorf("%q: got %q %q %v, want %q %q %v", c.msg, key, what, gpu, c.key, c.what, c.gpu)
		}
		if c.mustNotKey != "" && (strings.Contains(key, c.mustNotKey) || strings.Contains(what, c.mustNotKey)) {
			t.Errorf("%q: message text leaked: %q %q", c.msg, key, what)
		}
	}
}

func TestDiskKey(t *testing.T) {
	for in, want := range map[string]string{"sdq": "sdq", "sdq3": "sdq", "sdaa12": "sdaa", "nvme7n1": "nvme7", "nvme7n1p3": "nvme7", "nvme7c2n1": "nvme2",
		"mmcblk2p1": "mmcblk2", "mmcblk2": "mmcblk2", "vdb12": "vdb", "dm-3": "dm-3", "md5": "md5"} {
		if got := diskKey(t.TempDir(), in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

type fakeJournal struct {
	args    [][]string
	output  string
	fail    bool // cannot start
	exitErr bool // exits with an error, as with a cursor it cannot use
	stopped bool
}

func (f *fakeJournal) run(args []string) (io.Reader, func(), func() error, error) {
	f.args = append(f.args, args)
	if f.fail {
		return nil, nil, nil, fmt.Errorf("no journalctl")
	}
	wait := func() error {
		if f.exitErr || f.stopped {
			return fmt.Errorf("exit status 1")
		}
		return nil
	}
	return strings.NewReader(f.output), func() { f.stopped = true }, wait, nil
}

func entry(cursor string, usec int64, prio int, msg string) string {
	return fmt.Sprintf(`{"__CURSOR":%q,"__REALTIME_TIMESTAMP":"%d","PRIORITY":"%d","MESSAGE":%q}`+"\n", cursor, usec, prio, msg)
}

func TestKernelLogRead(t *testing.T) {
	f := &fakeJournal{}
	k := newKernelLog("", 0)
	k.run = f.run
	f.output = entry("c1", 1000_000000, 6, "Linux version 9.9-demo") +
		entry("c2", 1001_000000, 3, "amdgpu 0000:0a:00.0: [drm] *ERROR* ring gfx_0.0.0 timeout, signaled seq=1, emitted seq=2") +
		entry("c3", 1001_100000, 3, "amdgpu 0000:0a:00.0: [drm] *ERROR* Process information: process demo-game pid 4242 thread demo-game pid 4242") +
		entry("c4", 1002_000000, 6, "toolbox[11]: segfault at 0 ip 1 sp 2 error 4 in libsecret-thing.so[1+2]") +
		entry("c5", 1003_000000, 6, "toolbox[12]: segfault at 0 ip 1 sp 2 error 4 in libsecret-thing.so[1+2]") +
		entry("c5b", 1003_500000, 3, "amdgpu 0000:0a:00.0: amdgpu: [gfxhub0] retry page fault (src_id:0 ring:0 vmid:1 pasid:32769, for process other-game pid 77 thread other-game pid 77)") +
		`{"__CURSOR":"c6","__REALTIME_TIMESTAMP":"1004000000","PRIORITY":"6","MESSAGE":[104,105]}` + "\n"
	es, ok := k.read(1060)
	if !ok || len(es) != 3 || es[2].New != "GPU page fault (process other-game)" {
		t.Fatal(ok, es)
	}
	if es[0].Key != "amdgpu" || es[0].New != "GPU hang (process demo-game)" || es[0].Val != 1001 || es[0].T != 1060 {
		t.Fatal(es[0])
	}
	if es[1].Key != "toolbox" || es[1].Secs != 2 || es[1].Val != 1002 {
		t.Fatal(es[1])
	}
	for _, e := range es {
		if s := fmt.Sprint(e); strings.Contains(s, "libsecret") || strings.Contains(s, "seq=") {
			t.Fatal("message text kept:", s)
		}
	}
	if k.cursor != "c6" || strings.Join(f.args[0], " ") != "-k -q --no-pager -o json --output-fields=MESSAGE,PRIORITY" {
		t.Fatal(k.cursor, f.args[0])
	}
	f.output = ""
	if es, ok := k.read(1120); !ok || len(es) != 0 || !strings.Contains(strings.Join(f.args[1], " "), "--after-cursor=c6") {
		t.Fatal(es, ok, f.args[1])
	}
	// a restart in the same boot without a cursor goes on from the last record
	f2 := &fakeJournal{}
	k2 := newKernelLog("", 5000)
	k2.run = f2.run
	k2.read(5060)
	if !strings.Contains(strings.Join(f2.args[0], " "), "--since=@5000") {
		t.Fatal(f2.args[0])
	}
	f2.fail = true
	if _, ok := k2.read(5120); ok {
		t.Fatal("a journal that cannot be read must be reported")
	}
	// a cursor journalctl rejects: on by time from the last good read
	f3 := &fakeJournal{exitErr: true}
	k3 := newKernelLog("bad", 0)
	k3.run, k3.lastRead = f3.run, 7000
	if _, ok := k3.read(7060); ok || k3.cursor != "" || k3.since != 7000 {
		t.Fatal(ok, k3.cursor, k3.since)
	}
	f3.exitErr = false
	k3.read(7120)
	if !strings.Contains(strings.Join(f3.args[1], " "), "--since=@7000") {
		t.Fatal(f3.args[1])
	}
	line := eventLine(Record{T: 1060, Kind: "kernel", Key: "toolbox", New: "crashed (segfault)", Val: 1002, Secs: 2})
	if !strings.Contains(line, "kernel toolbox: crashed (segfault) (2 times)") || when(Record{T: 1060, Kind: "kernel", Val: 1002}) != 1002 {
		t.Fatal(line)
	}
}

func TestFlatpaks(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	link := func(base, kind, id, branch, commit string) {
		d := filepath.Join(base, kind, id, "x86_64", branch)
		os.MkdirAll(d, 0o755)
		os.Remove(filepath.Join(d, "active"))
		if err := os.Symlink(commit, filepath.Join(d, "active")); err != nil {
			t.Fatal(err)
		}
	}
	if _, found := flatpaks(root, home); found {
		t.Fatal("no Flatpak here")
	}
	sys := filepath.Join(root, "var/lib/flatpak")
	link(sys, "app", "org.example.Chat", "stable", "aaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	os.Symlink("x86_64/stable", filepath.Join(sys, "app/org.example.Chat/current"))
	link(sys, "runtime", "org.example.Platform", "24.08", "bbbbbbbbbbbbbbbb")
	link(sys, "runtime", "org.example.Platform", "25.08", "cccccccccccccccc")
	link(filepath.Join(home, ".local/share/flatpak"), "app", "org.example.Game", "beta", "dddddddddddd")
	got, found := flatpaks(root, home)
	want := map[string]string{"org.example.Chat": "aaaaaaaaaaaa", "org.example.Platform//24.08": "bbbbbbbbbbbb",
		"org.example.Platform//25.08": "cccccccccccc", "org.example.Game//beta (user)": "dddddddddddd"}
	if !found || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatal(got)
	}
	if s := eventLine(Record{Kind: "flatpak", Key: "org.example.Chat", Old: "aaaa", New: "eeee"}); !strings.Contains(s, "org.example.Chat updated") {
		t.Fatal(s)
	}
}

func TestBluetooth(t *testing.T) {
	root := t.TempDir()
	put(t, root, map[string]string{"sys/class/bluetooth/hci3/rfkill9/soft": "0", "sys/class/bluetooth/hci3/rfkill9/hard": "0"})
	c1, i1 := bluetooth(root)
	if c1["hci3"] != "0 links" || i1["hci3"] != "" {
		t.Fatal(c1, i1)
	}
	os.MkdirAll(filepath.Join(root, "sys/class/bluetooth/hci3:70"), 0o755)
	c2, i2 := bluetooth(root)
	if c2["hci3"] != "1 link" || i2["hci3"] != "70" || len(btReconnects(c1, i1, c2, i2)) != 0 {
		t.Fatal(c2, i2)
	}
	os.Remove(filepath.Join(root, "sys/class/bluetooth/hci3:70"))
	os.MkdirAll(filepath.Join(root, "sys/class/bluetooth/hci3:71"), 0o755) // gone and back between reads
	c3, i3 := bluetooth(root)
	if r := btReconnects(c2, i2, c3, i3); len(r) != 1 || r[0] != "hci3" {
		t.Fatal(r, c3, i3)
	}
	put(t, root, map[string]string{"sys/class/bluetooth/hci3/rfkill9/soft": "1"})
	if c, _ := bluetooth(root); c["hci3"] != "blocked" {
		t.Fatal(c)
	}
	if s := eventLine(Record{Kind: "bluetooth", Key: "hci3", Old: "1 link", New: "1 link"}); !strings.Contains(s, "made anew") {
		t.Fatal(s)
	}
}

func TestWakeReason(t *testing.T) {
	root := t.TempDir()
	put(t, root, map[string]string{
		"sys/power/pm_wakeup_irq":       "61",
		"proc/interrupts":               "           CPU0       CPU1\n  9:          0          0  IR-IO-APIC    9-fasteoi   acpi\n 61:        100          7  IR-PCI-MSI-0000:0c:00.3    0-edge      xhci_hcd\nNMI:          0          0   Non-maskable interrupts",
		"sys/class/wakeup/wakeup5/name": "0000:0c:00.3", "sys/class/wakeup/wakeup5/event_count": "3", "sys/class/wakeup/wakeup5/last_change_ms": "99000",
		"sys/class/wakeup/wakeup4/name": "PNP0C0C:00", "sys/class/wakeup/wakeup4/event_count": "2", "sys/class/wakeup/wakeup4/last_change_ms": "98500",
		"sys/class/wakeup/wakeup6/name": "PNP0C0E:00", "sys/class/wakeup/wakeup6/event_count": "1", "sys/class/wakeup/wakeup6/last_change_ms": "50000",
		"sys/class/wakeup/wakeup7/name": "never", "sys/class/wakeup/wakeup7/event_count": "0", "sys/class/wakeup/wakeup7/last_change_ms": "99500",
		// a wireless device's battery, named after its address
		"sys/class/wakeup/wakeup8/name": "hid-0a:1b:2c:3d:4e:5f-battery", "sys/class/wakeup/wakeup8/event_count": "4", "sys/class/wakeup/wakeup8/last_change_ms": "99800",
		"sys/class/wakeup/wakeup9/name": "demo_battery_0", "sys/class/wakeup/wakeup9/event_count": "4", "sys/class/wakeup/wakeup9/last_change_ms": "99900",
		"devices/psy/subsystem/.keep": "",
	})
	os.MkdirAll(filepath.Join(root, "class/power_supply"), 0o755)
	os.MkdirAll(filepath.Join(root, "devices/psy9"), 0o755)
	os.Symlink(filepath.Join(root, "class/power_supply"), filepath.Join(root, "devices/psy9/subsystem"))
	os.Symlink(filepath.Join(root, "devices/psy9"), filepath.Join(root, "sys/class/wakeup/wakeup9/device"))
	got := wakeReason(root, 98000, 100000) // the last sample before the suspend was at 98000
	if got != "interrupt 61 (xhci_hcd); wakeup sources active around the suspend: 0000:0c:00.3, PNP0C0C:00" {
		t.Fatal(got)
	}
	os.WriteFile(filepath.Join(root, "sys/power/pm_wakeup_irq"), nil, 0o600) // the kernel gives no data
	if got := wakeReason(root, 98800, 100000); got != "wakeup sources active around the suspend: 0000:0c:00.3" {
		t.Fatal(got)
	}
	if s := eventLine(Record{Kind: "suspend", Secs: 600, New: got}); !strings.Contains(s, "suspended (wake: interrupt 61 (xhci_hcd); wakeup sources") {
		t.Fatal(s)
	}
}

// The lines after a known message, the previous boot's end, and the bound.
func TestKernelLogDetails(t *testing.T) {
	f := &fakeJournal{}
	k := newKernelLog("", 0)
	k.run = f.run
	k.prevBoot, k.prevCursor = "0123abcd", "old"
	f.output = entry("p1", 500_000000, 3, "BUG: kernel NULL pointer dereference, address: 0000000000000008") +
		entry("p2", 500_000100, 1, "#PF: supervisor read access in kernel mode") +
		entry("p3", 500_000200, 4, "Oops: 0000 [#1] PREEMPT SMP NOPTI") +
		entry("p4", 509_000000, 3, "demodrv 0000:05:00.0: later failure")
	es, ok := k.read(1060)
	// read twice (previous boot, then this one), the same fake output both times
	if !ok || len(es) != 4 || !strings.Contains(strings.Join(f.args[0], " "), "_BOOT_ID=0123abcd --after-cursor=old") || strings.Contains(strings.Join(f.args[0], " "), "-k") {
		t.Fatal(ok, es, f.args)
	}
	if es[0].New != "kernel bug (oops)" || es[0].Secs != 0 || es[1].Key != "demodrv" || es[1].New != kernelOther || es[0].Val != 500 {
		t.Fatal(es)
	}
	k.read(1120)
	if k.prevBoot != "" || len(f.args) != 3 {
		t.Fatal("the previous boot is read once", f.args)
	}
	// more than the bound: journalctl is stopped, the read still counts
	big := strings.Repeat(entry("b", 1, 6, strings.Repeat("x", 1000)), kernelReadMax/1000+10)
	f2 := &fakeJournal{output: big}
	k2 := newKernelLog("", 0)
	k2.run = f2.run
	if _, ok := k2.read(1); !ok || !f2.stopped || k2.cursor != "b" {
		t.Fatal(ok, f2.stopped, k2.cursor)
	}
}

// The namespace nvmeXnY is named by the controller sysfs links it to.
func TestDiskKeyController(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "sys/block/nvme4n1"), 0o755)
	os.Symlink("../../nvme6", filepath.Join(root, "sys/block/nvme4n1/device"))
	if got := diskKey(root, "nvme4n1p2"); got != "nvme6" {
		t.Fatal(got)
	}
}

// Lines after a known message are not counted again, unless another driver wrote them.
func TestKernelFollowLines(t *testing.T) {
	var c kernelClasses
	c.add("usb 7-2: device descriptor read/64, error -71", 3, 1_000000)
	c.add("    continuation without a driver", 3, 1_200000)
	c.add("usb 7-2: some detail of the same failure", 3, 1_300000)
	c.add("demonet 0000:06:00.0: link failure", 3, 1_500000)
	c.add("toolbox[1]: segfault at 0 ip 1 sp 2 error 4 in demo[1+2]", 6, 2_000000)
	c.add("BTRFS error (device dm-9): bdev errs", 3, 2_100000)
	var got []string
	for _, e := range c.events(9) {
		got = append(got, e.Key+": "+e.New)
	}
	want := "USB port 7-2: device did not start (enumeration error)|demonet: other error|toolbox: crashed (segfault)|BTRFS: other error"
	if strings.Join(got, "|") != want {
		t.Fatal(got)
	}
}
