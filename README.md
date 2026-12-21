<div align="center">

<img src="assets/logo.png" alt="Azor logo" width="260">

<h1>Azor</h1>

<p><b>Local desktop telemetry for you and your coding agent</b></p>

<p>
<a href="https://archlinux.org"><img src="assets/archlinux.svg" alt="Arch Linux" title="Arch Linux" height="40"></a>
&nbsp;&nbsp;&nbsp;
<a href="https://cachyos.org"><img src="assets/cachyos.svg" alt="CachyOS" title="CachyOS" height="40"></a>
</p>

</div>

Azor is a small telemetry daemon and CLI. It records load, temperatures, disks, services, configuration and package changes, crashes and hardware errors from kernel messages, and devices coming and going. An optional hook gives your coding agent a one-line summary when a session starts. The Azor skill lets Claude Code or Codex look up the history when you ask what happened. Hardware is detected automatically. Azor runs as your user and makes no network connections. Output sent to an agent becomes part of its conversation.

## Installation

Needs Go 1.22 or newer.

```sh
git clone https://github.com/ultherego/azor.git
cd azor/packaging/local
makepkg -si
systemctl --user enable --now azor
```

Or without root, from the project directory:

```sh
make install
```

`make install` also installs the Azor skill for each coding agent found on `PATH`. If both are present, it installs a separate copy for each. Use `make install INSTALL_SKILL=0` to install just the recorder and CLI.

| Agent | Executable | User skill |
| --- | --- | --- |
| Claude Code | `claude` | `~/.claude/skills/azor/SKILL.md`, or under `$CLAUDE_CONFIG_DIR` |
| Codex | `codex` | `~/.agents/skills/azor/SKILL.md` |

After a package installation, run `azor install-skill` to detect the agents again. Use `azor install-skill claude` or `azor install-skill codex` to select one explicitly. For the optional Claude Code startup hook, see [claude/README.md](claude/README.md).

## Configuration

Optional: everything is detected without it. `azor init` creates `~/.config/azor/azor.conf`, where you can add your own things or switch something off:

```ini
# collect everything except network traffic
modules = all, -network

# follow these programs: their load, and when they start and end
watch.processes = firefox, steam

# report when this file changes (it is never opened)
watch.files = ~/scripts/backup.sh

# report when this service starts, stops or fails
watch.units = docker.service

# do not report this timer
ignore.timers = man-db

# warn when the CPU reaches 85 C
alert.cpu_temp = 85
```

Apply it with `systemctl --user restart azor`.

Motherboard fans, SATA disk temperatures and disk health (SMART) need a package or a root command, once: see [DOCS.md](DOCS.md).

### Desktop notifications (optional)

Off by default. `azor notify on` makes the recorder show a desktop notification when an alert starts (the same alert at most once in 10 minutes); `azor notify problems` also shows one when a service or a scheduled job fails, a program crashes or is killed for lack of memory, or the kernel reports a disk or GPU failure (the same problem at most once in 6 hours; not what happened before the recorder started or while the computer shuts down). `azor notify off` stops it, `azor notify test` sends a test. Needs `notify-send` (libnotify).

## Security

See [SECURITY.md](SECURITY.md): what Azor never reads, how names are made safe for Claude, and how to report a problem.

## How it works

1. **Record** – a small background service reads the sensors every 2 seconds and stores the average and the peak every 10 seconds.
2. **Keep** – the data stays on your computer, in `~/.local/state/azor`: every sample for 7 days, then hourly summaries for 30 days and daily ones for 90 days. When an alert starts, Azor also takes a snapshot of who was busy. Reboots, shutdowns, suspends and interruptions are told apart, so a gap in the data has a reason.
3. **Tell** – an optional session-start hook passes one line of current state to the coding agent.
4. **Ask** – when you ask what happened, the agent runs `azor` to read the history. You can do the same:

```sh
azor                      # now
azor range 12:00 15:00    # what happened between 12:00 and 15:00
azor events               # alerts, changes, boots, suspends
azor mark                 # mark an incident and take a snapshot now
azor snapshot latest      # who was busy at the last alert or mark
azor compare update       # before and after the last update
azor problems             # what keeps coming back (30 days)
azor desktop              # detected desktop, displays and restarts
azor health               # problems such as a needed reboot
azor timers               # backups and other scheduled jobs, with 30-day runs
azor json now             # the same views as JSON, for scripts and agents
```

Run `azor mark` in a terminal or bind it to a desktop shortcut. It asks the running daemon for a snapshot and adds a `MARK` entry to `azor events`. Use the timestamp to locate surrounding samples with `azor range`. Manual marks use the `snapshots` module and share its retention.

Keys, passwords, the clipboard, browsers and shell history are off limits, even if you list them in the configuration. The service runs without root and without internet access, and can write only its own data.
