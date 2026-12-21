package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"
)

// USB devices and network links. Names come from the device descriptors;
// serial numbers and addresses are not read.

// usbDevices returns the number of devices per name and, per name, the kernel's
// bus/device numbers. The kernel gives a device a new number each time it is
// enumerated, so a changed number with the same count is a reconnect, even one
// shorter than the interval between two reads.
func usbDevices(root string) (counts, ids map[string]string) {
	n := map[string]int{}
	nums := map[string][]string{}
	for _, e := range dirNames(root+"/sys/bus/usb/devices", nil) {
		if strings.Contains(e, ":") { // an interface of a device
			continue
		}
		d := root + "/sys/bus/usb/devices/" + e
		vendor := readStr(d + "/idVendor")
		if vendor == "" || readStr(d+"/bDeviceClass") == "09" { // hubs come and go with their ports
			continue
		}
		name := strings.TrimSpace(readStr(d+"/manufacturer") + " " + readStr(d+"/product"))
		if name == "" {
			name = vendor + ":" + readStr(d+"/idProduct")
		}
		name = cleanTo(name, 60)
		n[name]++
		nums[name] = append(nums[name], readStr(d+"/busnum")+"-"+readStr(d+"/devnum"))
	}
	counts, ids = map[string]string{}, map[string]string{}
	for k, v := range n {
		counts[k] = fmt.Sprint(v)
		sort.Strings(nums[k])
		ids[k] = strings.Join(nums[k], ",")
	}
	return counts, ids
}

// usbReconnects lists the names whose count stayed the same while their device
// numbers changed between two reads.
func usbReconnects(oldCounts, oldIDs, counts, ids map[string]string) []string {
	var out []string
	for k, v := range ids {
		if o, ok := oldIDs[k]; ok && o != v && oldCounts[k] == counts[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// netLinks returns the state of each physical link and the kernel's count of
// carrier changes. The count grows on every up and down, so a link that went
// down and up between two reads shows as a higher count with the same state.
func netLinks(root string) (states map[string]string, changes map[string]int64) {
	states, changes = map[string]string{}, map[string]int64{}
	for _, e := range dirNames(root+"/sys/class/net", nil) {
		d := root + "/sys/class/net/" + e
		var st syscall.Stat_t
		if syscall.Stat(d+"/device", &st) != nil { // virtual: bridges, tunnels, containers
			continue
		}
		v := readStr(d + "/operstate")
		if v == "" {
			continue
		}
		if s, ok := readNum(d + "/speed"); ok && s > 0 && v == "up" {
			v += fmt.Sprintf(" %.0f Mb/s", s)
		}
		states[e] = v
		if c, ok := readNum(d + "/carrier_changes"); ok {
			changes[e] = int64(c)
		}
	}
	return states, changes
}

// linkFlaps lists the links whose state is the same as at the last read while
// the carrier changed in between, with the number of changes.
func linkFlaps(oldStates map[string]string, oldChanges map[string]int64, states map[string]string, changes map[string]int64) map[string]int64 {
	out := map[string]int64{}
	for k, c := range changes {
		if o, ok := oldChanges[k]; ok && c > o && oldStates[k] == states[k] {
			out[k] = c - o
		}
	}
	return out
}

// jsonOut wraps output for programs: a version, what it is and when.
func jsonOut(w io.Writer, kind string, data any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"azor_json": 1, "kind": kind, "generated": time.Now().Unix(), "data": data})
}

// cmdJSON gives the main views as JSON for agents and scripts.
func cmdJSON(w io.Writer, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: azor json now|events [SPAN]|snapshots [SPAN]|timers|health")
	}
	what, rest := args[0], args[1:]
	switch what {
	case "now":
		b, err := os.ReadFile(stateFile())
		if err != nil {
			return fmt.Errorf("no live state; is the daemon running?")
		}
		var s State
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		s.clean()
		return jsonOut(w, "now", s)
	case "events", "snapshots":
		from, to, err := since(rest)
		if err != nil {
			return err
		}
		out := []Record{}
		err = loadAll(dataDir(), from, to, func(r Record) {
			if what == "events" {
				if event, ok := r.asEvent(); ok {
					out = append(out, event)
				}
			} else if r.Type == "snapshot" {
				out = append(out, r)
			}
		})
		if err != nil {
			return err
		}
		return jsonOut(w, what, out)
	case "timers":
		cfg, _ := loadConfig()
		ts, ok, unk := readTimers(cfg.IgnoreTimers)
		if !ok {
			return fmt.Errorf("systemd timers are not available")
		}
		ts = mergeTimers(nil, ts, nil, knownRuns(dataDir(), time.Now(), cfg.Retention))
		return jsonOut(w, "timers", map[string]any{"timers": ts, "unknown": unk})
	case "health":
		h := newHealth("")
		_, problems := h.run(time.Now())
		checks, missing := map[string]string{}, []string{}
		for _, c := range h.checks {
			if h.found[c.name] {
				checks[c.name] = clean(h.current[c.name])
			} else {
				missing = append(missing, c.name)
			}
		}
		return jsonOut(w, "health", map[string]any{"checks": checks, "not_available": missing, "not_enabled": h.notEnabled(), "problems": problems})
	}
	return fmt.Errorf("unknown view %q", what)
}

// cmdExport prints the raw records of a span, one JSON object per line, for
// attaching to a bug report; review it before sharing.
func cmdExport(w io.Writer, args []string) error {
	from, to, err := since(args)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	return load(dataDir(), from, to, func(r Record) { enc.Encode(r) })
}
