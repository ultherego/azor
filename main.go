// Azor is a small desktop telemetry recorder: a daemon that stores hardware
// history as JSONL, and a query command that explains what happened when.
package main

import (
	"fmt"
	"os"
	"path/filepath"
)

const usage = `azor - desktop telemetry recorder

Usage:
  azor                      current state
  azor range FROM TO        what happened in a time range
  azor range DURATION       the same until now (e.g. 6h, 7d)
  azor peaks [DURATION]     highest values (default 24h)
  azor events [DURATION]    alerts, gaps and starts (default 24h)
  azor status               daemon health, storage and Azor's own CPU and memory
  azor brief                one short line (for hooks)
  azor hardware             detected sensors and alert limits
  azor desktop              detected desktop, displays and its parts
  azor mark                 mark an incident and take a snapshot now
  azor snapshots [SPAN]     snapshots taken on alerts or manual marks
  azor snapshot latest|N|HH:MM  one snapshot in detail
  azor compare update|boots  before/after the last update, or the last two boots
  azor compare FROM1 TO1 FROM2 TO2  any two ranges
  azor problems [SPAN]      what keeps coming back (default 30d)
  azor json now|events|snapshots|timers|health  the same as JSON, for programs
  azor export [SPAN]        raw records as JSON lines (review before sharing)
  azor health               detected health checks and problems
  azor docs                 optional sources: what to install or enable as root
  azor timers               scheduled jobs and their last result
  azor init                 create ~/.config/azor/azor.conf
  azor install-skill [claude|codex]  install for agents found on PATH or select one
  azor files                detected configuration files
  azor config               effective configuration
  azor daemon               run the collector (used by systemd)
  azor notify [on|problems|off|test]  desktop notifications for alerts, or for
                            alerts and failures (off by default)

Times: HH:MM, "YYYY-MM-DD HH:MM", or now. Durations: 30m, 6h, 72h, 7d.
`

func dataDir() string {
	if d := os.Getenv("AZOR_DATA"); d != "" {
		return d
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".local", "state")
	}
	return filepath.Join(base, "azor")
}

func stateFile() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if os.Getenv("AZOR_DATA") != "" || base == "" {
		base = dataDir()
	} else {
		base = filepath.Join(base, "azor")
	}
	return filepath.Join(base, "state.json")
}

func main() {
	args := os.Args[1:]
	cmd := "now"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "now":
		err = cmdNow(os.Stdout)
	case "range":
		err = cmdRange(os.Stdout, args)
	case "peaks":
		err = cmdPeaks(os.Stdout, args)
	case "events":
		err = cmdEvents(os.Stdout, args)
	case "status":
		err = cmdStatus(os.Stdout)
	case "brief":
		err = cmdBrief(os.Stdout)
	case "hardware":
		err = cmdHardware(os.Stdout)
	case "desktop":
		err = cmdDesktop(os.Stdout)
	case "health":
		err = cmdHealth(os.Stdout)
	case "mark":
		err = cmdMark(os.Stdout, args)
	case "snapshots", "snapshot":
		err = cmdSnapshots(os.Stdout, os.Args[2:])
	case "compare":
		err = cmdCompare(os.Stdout, os.Args[2:])
	case "problems":
		err = cmdProblems(os.Stdout, os.Args[2:])
	case "json":
		err = cmdJSON(os.Stdout, os.Args[2:])
	case "export":
		err = cmdExport(os.Stdout, os.Args[2:])
	case "timers":
		err = cmdTimers(os.Stdout)
	case "init":
		err = cmdInit(os.Stdout)
	case "install-skill":
		err = cmdInstallSkill(os.Stdout, args)
	case "files":
		err = cmdFiles(os.Stdout)
	case "config":
		err = cmdConfig(os.Stdout)
	case "daemon":
		err = runDaemon()
	case "docs":
		_, err = os.Stdout.Write(docsText)
	case "notify":
		err = cmdNotify(os.Stdout, args)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "azor:", err)
		os.Exit(1)
	}
}
