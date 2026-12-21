#!/usr/bin/env bash
# Integration tests: the real daemon and CLI in throw-away directories, with a
# fake /proc for the boot id and boot clock, and a fake systemctl.
#   bash test/integration.sh [scenario...]
set -uo pipefail
cd "$(dirname "$0")/.."
ROOT=$(mktemp -d)
trap 'pkill -f "$ROOT/azor daemon" 2>/dev/null; [ -n "${KEEP:-}" ] || rm -rf "$ROOT"' EXIT
[ -n "${KEEP:-}" ] && echo "kept: $ROOT"
go build -o "$ROOT/azor" . || exit 1

pass=0 fail=0
ok() { printf '  \033[32mok\033[0m   %s\n' "$*"; pass=$((pass + 1)); }
bad() { printf '  \033[31mFAIL\033[0m %s\n' "$*"; fail=$((fail + 1)); }
check() { # check "name" command...: passes when the command succeeds
	local name=$1; shift
	if "$@" >/dev/null 2>&1; then ok "$name"; else bad "$name"; fi
}

# fresh environment for one scenario
setup() {
	H="$ROOT/$1"
	mkdir -p "$H/state/azor" "$H/run" "$H/cfg/azor" "$H/proc/sys/kernel/random" "$H/bin"
	mkdir -p "$H/sysrun/systemd/sessions"
	echo "11111111-1111-1111-1111-111111111111" >"$H/proc/sys/kernel/random/boot_id"
	echo "1000.00 2000.00" >"$H/proc/uptime"
	printf 'sample = 1s\ninterval = 5s\nprocess_interval = 10s\nmodules = %s\n%s\n' "${MODULES:-cpu, memory, pressure, snapshots}" "${EXTRA:-}" >"$H/cfg/azor/azor.conf"
	cat >"$H/bin/systemctl" <<'S'
#!/bin/sh
[ "$*" = "--system is-system-running" ] && { cat "$(dirname "$0")/system-state" 2>/dev/null || echo running; exit 0; }
[ "$*" = "--user is-system-running" ] && { cat "$(dirname "$0")/user-state" 2>/dev/null || echo running; exit 0; }
exit 1
S
	chmod +x "$H/bin/systemctl"
	cat >"$H/bin/loginctl" <<'S'
#!/bin/sh
cat "$(dirname "$0")/sessions.json" 2>/dev/null || echo '[]'
S
	chmod +x "$H/bin/loginctl"
}
# login SESSION...: logind now has these sessions of this user
login() {
	rm -f "$H/sysrun/systemd/sessions/"*
	local list="" s
	for s in "$@"; do
		: >"$H/sysrun/systemd/sessions/$s"
		list="$list${list:+,}{\"session\":\"$s\",\"uid\":$(id -u),\"class\":\"user\"}"
	done
	echo "[$list]" >"$H/bin/sessions.json"
}
vars() { ENV=(env HOME="$H" XDG_STATE_HOME="$H/state" XDG_RUNTIME_DIR="$H/run" XDG_CONFIG_HOME="$H/cfg" AZOR_TEST_PROC="$H/proc" AZOR_TEST_RUN="$H/sysrun" PATH="$H/bin:$PATH"); }
az() { vars; "${ENV[@]}" "$ROOT/azor" "$@"; }
# The daemon is started directly, not through a function: in the background a
# function runs in a subshell, and $! would be that subshell, not the daemon.
start() {
	vars
	rm -f "$H/run/azor/state.json"
	"${ENV[@]}" "$ROOT/azor" daemon 2>>"$H/err" &
	PID=$!
	if [ "$#" -gt 0 ]; then
		waitfor "$@"
	else
		waitfor "state" test -f "$H/run/azor/state.json"
	fi
}
waitfor() { # waitfor what command...: up to 30 s
	local what=$1; shift
	for _ in $(seq 1 60); do "$@" >/dev/null 2>&1 && return 0; sleep 0.5; done
	echo "    (timed out waiting for $what)"; return 1
}
stopd() { kill -TERM "$PID" && wait "$PID" 2>/dev/null; true; }
killd() { kill -KILL "$PID" && wait "$PID" 2>/dev/null; true; }
events() { az events 1h; }
has() { events | grep -E "$1" >/dev/null; }  # not -q: with pipefail an early exit of grep fails the pipe
count() { events | grep -cE "$1"; }
snap_has() { az snapshots | grep -E "$1" >/dev/null; }  # not -q: with pipefail an early exit of grep fails the pipe
latest_has() { az snapshot latest | grep -E "$1" >/dev/null; }  # not -q: with pipefail an early exit of grep fails the pipe
range_has() { az range "$(date -d '-2 hours' '+%F %H:%M')" now | grep -E "$1" >/dev/null; }  # not -q: with pipefail an early exit of grep fails the pipe

scenario_stop_start() {
	echo "== stop and start in the same boot"
	setup stop; start
	check "status shows what the running daemon costs" grep -qE '^cost: CPU [0-9.]+% .* memory [1-9][0-9.]* MB now' <<<"$(az status)"
	stopd
	check "status shows no cost without a daemon" sh -c "! grep -q '^cost: ' <<E
$(az status)
E"
	check "a clean stop is recorded" has 'daemon stopped'
	start; stopd
	check "no interruption after a clean stop" test "$(count 'INTR')" = 0
	check "no new boot in the same boot" test "$(count 'BOOT')" = 0
}

scenario_interrupted() {
	echo "== the daemon is killed"
	setup intr; start; sleep 2; killd
	start; stopd
	check "the interruption is recorded" has 'INTR +Azor ended without stopping'
	check "it is not called a new boot" test "$(count 'BOOT')" = 0
}

scenario_boot() {
	echo "== a new boot after a clean shutdown, then after a power loss"
	setup boot; start
	echo stopping >"$H/bin/system-state"; stopd; rm -f "$H/bin/system-state"
	check "the shutdown is recorded" has 'system shutting down'
	echo "22222222-2222-2222-2222-222222222222" >"$H/proc/sys/kernel/random/boot_id"
	start
	check "a new boot is recorded" has 'BOOT +new boot'
	check "a recorded shutdown is not unexpected" test "$(count 'without a recorded shutdown')" = 0
	killd # power loss: nothing written at the end
	echo "33333333-3333-3333-3333-333333333333" >"$H/proc/sys/kernel/random/boot_id"
	start; stopd
	check "an unrecorded end of a boot is reported" has 'without a recorded shutdown'
	check "it is not called a freeze or crash" test "$(events | grep -ciE 'freeze[^,]|crash')" = 0
}

scenario_logout() {
	echo "== a logout is told from a stop of Azor alone"
	setup logout; start
	stopd # Azor alone: the session goes on
	check "a stop of Azor alone is not a logout" test "$(count 'session ended')" = 0
	start
	echo stopping >"$H/bin/user-state"; stopd; rm -f "$H/bin/user-state"
	check "a logout is recorded" has "daemon stopped: the user's session ended"
	check "it is not a shutdown" test "$(count 'system shutting down')" = 0
}

scenario_logout_lingering() {
	echo "== a logout while Azor goes on (lingering) is recorded from logind"
	MODULES="cpu, desktop" setup linger; login 2; start; sleep 2
	login 4 # logged out of 2 and back in as 4, between two samples
	waitfor "logout event" has 'session 2 ended \(logout\)'
	check "the logout is recorded" has 'session 2 ended \(logout\)'
	check "the new login is recorded" has 'session 4 started'
	check "Azor did not stop" test "$(count 'daemon stopped')" = 0
	stopd
}

scenario_notify() {
	echo "== notify: off by default; once on, an alert becomes one desktop notification"
	EXTRA="alert.mem = 1" setup notify
	printf '#!/bin/sh
printf "%%s\n" "$*" >>"$(dirname "$0")/notified"
' >"$H/bin/notify-send"
	chmod +x "$H/bin/notify-send"
	start; waitfor "alert" has 'ALERT'; stopd
	check "nothing is sent while it is off" test ! -e "$H/bin/notified"
	az notify on >/dev/null
	check "on is written to the user's file" grep -qx 'notify = alerts' "$H/cfg/azor/azor.conf"
	notify_on() { az notify | grep -E 'on \(alerts\)' >/dev/null; }
	check "status says on" notify_on
	start; waitfor "notification" test -s "$H/bin/notified"; sleep 3; stopd
	check "the alert is shown" grep -q 'Azor: ' "$H/bin/notified"
	check "the same alert is not repeated" test "$(wc -l <"$H/bin/notified")" = 1
	az notify test >/dev/null
	check "a test can be sent" grep -q 'Azor: test' "$H/bin/notified"
	az notify off >/dev/null
	check "off is written" grep -qx 'notify = off' "$H/cfg/azor/azor.conf"
}

scenario_notify_problems() {
	echo "== notify problems: a service that fails becomes one notification, not at the start or a shutdown"
	MODULES="cpu, services" EXTRA="notify = problems" setup problems
	cat >"$H/bin/systemctl" <<'S'
#!/bin/sh
d=$(dirname "$0")
case "$*" in
"--system is-system-running") cat "$d/system-state" 2>/dev/null || echo running ;;
"--user is-system-running") echo running ;;
"--system list-units"*) cat "$d/failed" 2>/dev/null; exit 0 ;;
"--user list-units"*) exit 0 ;;
*) exit 1 ;;
esac
S
	printf '#!/bin/sh
printf "%%s\n" "$*" >>"$(dirname "$0")/notified"
' >"$H/bin/notify-send"
	printf '#!/bin/sh
exit 0
' >"$H/bin/journalctl"
	chmod +x "$H/bin/notify-send" "$H/bin/journalctl"
	echo "old.service loaded failed failed Old" >"$H/bin/failed"
	start; sleep 2
	echo "new.service loaded failed failed New" >>"$H/bin/failed"
	waitfor "notification" test -s "$H/bin/notified"
	check "the failed service is shown" grep -q 'service failed: new ' "$H/bin/notified"
	check "what had failed before the start is not" sh -c "! grep -q old '$H/bin/notified'"
	echo stopping >"$H/bin/system-state"
	echo "late.service loaded failed failed Late" >>"$H/bin/failed"
	waitfor "late failure" has 'FAILED late'; sleep 1; stopd
	check "a failure while shutting down is recorded, not shown" test "$(wc -l <"$H/bin/notified")" = 1
}

scenario_suspend() {
	echo "== suspend: the boot clock jumps, the monotonic clock does not"
	setup sleep; start; sleep 2
	echo "4600.00 2000.00" >"$H/proc/uptime" # 3600 s more than the real time passed
	waitfor "suspend event" has 'resumed after'
	stopd
	local secs; secs=$(events | grep -oE 'resumed after [0-9hms]+' | head -1)
	check "the suspend is recorded ($secs)" has 'resumed after 59m5[0-9]s|resumed after 1h0m'
	check "a suspend is not also a gap" test "$(count 'GAP')" = 0
	check "range shows the suspended time" range_has 'suspended'
	check "range reports data per group" range_has 'data per group'
}

scenario_snapshot() {
	echo "== a snapshot when an alert starts, and one 10 s later"
	EXTRA="alert.mem = 1" setup snap; start
	waitfor "first snapshot" snap_has 'mem$'
	waitfor "follow-up snapshot" snap_has '10 s later'
	stopd
	check "the alert itself is recorded" has 'ALERT'
	check "only one snapshot per minute (plus its follow-up)" test "$(az snapshots | grep -cE '^ +[0-9]+ ')" -le 3
	check "a snapshot names processes" latest_has 'CPU over 1 s'
}

# Old day files are written by hand: three days of samples, an update with a
# worse idle temperature after it, alerts and a failed timer.
make_history() {
	python3 - "$H/state/azor" <<'P'
import json, sys, time, datetime
d = sys.argv[1]
now = time.time()
def day(t): return datetime.datetime.fromtimestamp(t).strftime('%Y-%m-%d')
files = {}
def put(r):
    r['v'] = 1
    files.setdefault(day(r['t']), []).append(json.dumps(r))
upd = int(now - 3 * 86400)                      # the update, 3 days ago
for t in range(upd - 30 * 3600, upd + 30 * 3600, 60):
    hot = 8 if t >= upd else 0                  # idle CPU 8 C warmer after it
    put({'t': t, 'type': 'sample', 'secs': 60, 'avg': {'cpu': 5, 'cpu_temp': 40 + hot, 'mem': 30}, 'max': {'cpu': 9}})
put({'t': upd, 'type': 'event', 'kind': 'package', 'key': 'upgraded 3', 'new': 'linux-test'})
put({'t': upd + 7200, 'type': 'event', 'kind': 'package', 'key': 'installed 1', 'new': 'some-app'})  # not an update
for i in range(3):
    a = upd + 3600 * (i + 1)
    put({'t': a, 'type': 'event', 'kind': 'alert', 'key': 'psi_memory', 'val': 30})
    put({'t': a, 'type': 'snapshot', 'key': 'psi_memory', 'top_cpu': [{'name': 'hungry', 'cpu': 90}]})
    put({'t': a + 120, 'type': 'event', 'kind': 'clear', 'key': 'psi_memory', 'val': 40, 'secs': 120})
for i, res in enumerate(['ok', 'failed: exit-code', 'ok']):
    put({'t': upd + 7200 * i, 'type': 'event', 'kind': 'timer', 'key': 'backup', 'new': res, 'old': res, 'val': upd + 7200 * i})
for k, v in files.items():
    open(f'{d}/{k}.jsonl', 'w').write('\n'.join(v) + '\n')
print(len(files))
P
}

scenario_longterm() {
	echo "== old day files are summed up before they are removed"
	EXTRA="retention = 1" MODULES="cpu, memory" setup long
	make_history >/dev/null
	local before; before=$(ls "$H/state/azor" | grep -c '\.jsonl$')
	start; stopd
	local after; after=$(ls "$H/state/azor" | grep -cE '^[0-9-]+\.jsonl$')
	check "old day files removed ($before -> $after)" test "$after" -lt "$before"
	check "hourly summaries written" grep -q '"type":"hour"' "$H/state/azor/history.jsonl"
	check "daily summaries written" grep -q '"type":"day"' "$H/state/azor/history.jsonl"
	check "events kept" grep -q '"kind":"package"' "$H/state/azor/history.jsonl"
	local r; r=$(az range "$(date -d '-80 hours' '+%F %H:%M')" "$(date -d '-74 hours' '+%F %H:%M')")
	check "range for an old period has data" grep -qE '[0-9]+ hourly or daily summaries' <<<"$r"
	local c; c=$(az compare update)
	echo "$c" | sed 's/^/      /' | head -12
	check "compare finds the update" grep -q 'linux-test\|upgraded 3' <<<"$c"
	# about 40 and 48: the hour of the update mixes minutes from before and
	# after it, by how far into its hour the update fell
	check "compare shows the warmer CPU (about 40 -> about 48)" grep -qE 'CPU temperature C +40\.[0-4] +4(7\.[5-9]|8\.0)' <<<"$c"
	local p; p=$(az problems)
	echo "$p" | sed 's/^/      /'
	check "problems counts the alerts" grep -qE 'memory stall: 3x' <<<"$p"
	check "problems names the busiest program" grep -q 'hungry (3 of 3' <<<"$p"
	check "problems counts the failed run" grep -q 'backup: 1 failed of 3' <<<"$p"
	check "snapshots of removed days are listed from the history" test "$(az snapshots 30d | grep -c 'psi_memory')" = 3
	start; stopd
	check "summing up is not repeated" test -z "$(grep -oE '"t":[0-9]+,"type":"(day|hour)".*"src":"[^"]+"' "$H/state/azor/history.jsonl" | sed -E 's/^("t":[0-9]+,"type":"[a-z]+").*("src":"[^"]+")$/\1 \2/' | sort | uniq -d)"
	check "daily summaries are split at midnight" test "$(grep -c '"type":"day"' "$H/state/azor/history.jsonl")" -ge 3
}

lacks() { ! grep -qiE "$1" <<<"$2"; }
not_flagged() { ! grep -E 'RAM used.*\(' <<<"$1"; }

scenario_compare_raw() {
	echo "== compare on day files: the idle columns"
	MODULES="cpu" setup craw
	make_history >/dev/null
	local c; c=$(az compare update)
	echo "$c" | sed 's/^/      /' | sed -n '2,7p'
	check "idle time is found (all samples are idle)" grep -qE 'before .*idle [23][0-9]h' <<<"$c"
	check "no hourly summaries are claimed without a history file" sh -c "! test -e '$H/state/azor/history.jsonl'"
	check "the source is samples on both sides" test "$(grep -c '(samples)' <<<"$c")" = 2
	check "idle columns show 40 -> 48 and the change" grep -qE 'CPU temperature C +40\.0 +48\.0 +40\.0 +48\.0 +\(\+8\.0\)' <<<"$c"
	check "unchanged metrics are not flagged" not_flagged "$c"
}

scenario_space() {
	echo "== the disk limit: oldest days go early, summed up first; today's file stays"
	EXTRA="max_disk = 10" MODULES="cpu, memory" setup space
	python3 - "$H/state/azor" <<'P'
import json, sys, time, datetime
d, now, pad = sys.argv[1], time.time(), 'x' * 200
for back in (3, 2, 1):  # three old days of about 4 MB each
    base = int(now - back * 86400)
    with open(d + '/' + datetime.datetime.fromtimestamp(base).strftime('%Y-%m-%d') + '.jsonl', 'w') as f:
        for i in range(12000):
            f.write(json.dumps({'v': 1, 't': base - 43200 + i * 3, 'type': 'sample', 'secs': 3, 'avg': {'cpu': 5, 'mem': 30}, 'facts': {'pad': pad}}) + '\n')
P
	local before; before=$(du -sm "$H/state/azor" | cut -f1)
	start; stopd
	local after; after=$(du -sm "$H/state/azor" | cut -f1)
	check "history shrank under the limit (${before} -> ${after} MB)" test "$(du -sb "$H/state/azor" | cut -f1)" -le 10000000
	check "a SPACE event names the removed day" has 'SPACE +day [0-9-]+ removed before the retention'
	check "today's file is kept" test -f "$H/state/azor/$(date +%F).jsonl"
	check "the removed day was summed up first" grep -q '"type":"hour"' "$H/state/azor/history.jsonl"
	check "status shows the share of the limit" grep -qE 'disk limit: [0-9]+% of max_disk = 10 MB' <<<"$(az status)"
	local r; r=$(az range "$(date -d '-3 days -6 hours' '+%F %H:%M')" "$(date -d '-3 days -2 hours' '+%F %H:%M')")
	check "a removed day still answers from hourly summaries" grep -qE '[0-9]+ hourly or daily summaries' <<<"$r"
	local n; n=$(count 'SPACE')
	start
	local b; b=$(az brief)
	stopd
	check "the hook line mentions the disk limit" grep -q 'disk limit: samples of [0-9-]* removed early' <<<"$b"
	check "nothing more is removed below the limit ($n SPACE events)" test "$(count 'SPACE')" = "$n"
}

scenario_snapshot_config() {
	echo "== snapshot settings: no follow-up, fewer processes"
	EXTRA=$'alert.mem = 1\nsnapshot.followup = off\nsnapshot.top = 2' setup snapcfg; start
	waitfor "first snapshot" snap_has 'mem$'
	sleep 13
	stopd
	check "no follow-up snapshot when it is off" test "$(az snapshots | grep -c 'later')" = 0
	local l; l=$(az snapshot latest | grep 'CPU over 1 s')
	check "a snapshot was listed with its processes" test -n "$l"
	check "at most 2 processes listed ($(awk -F', ' '{print NF}' <<<"$l"))" test "$(awk -F', ' '{print NF}' <<<"$l")" -le 2
	local c; c=$(az config)
	check "config shows the snapshot settings" grep -qE 'snapshot.followup = off' <<<"$c"
	check "config shows the disk limit" grep -qE 'max_disk = 200 MB' <<<"$c"
}

scenario_journal() {
	echo "== journal: error counts with their coverage, health checks of the journal"
	MODULES="cpu, journal, health" setup journal; start; sleep 3; stopd
	local r; r=$(az range "$(date -d '-1 hour' '+%F %H:%M')" now)
	check "range counts journal errors" grep -q '^Journal errors' <<<"$r"
	check "range gives the journal coverage" grep -qE '^  journal coverage: (entries for [0-9]+% of the range|unknown)' <<<"$r"
	check "no log message text in the output" lacks 'MESSAGE|"msg' "$r"
	local h; h=$(az health)
	check "health has the journal access check" grep -qE '^  journal_access +(readable|only own entries)|Not available here:.*journal_access' <<<"$h"
	check "health has the journal kept check" grep -qE '^  journal_kept +(under 1 day|1 to 7 days|7 to 30 days|over 30 days)|Not available here:.*journal_kept' <<<"$h"
}

scenario_skill() {
	echo "== install-skill detects Claude Code and Codex independently"
	install_detected() { vars; "${ENV[@]}" PATH="$H/bin" "$ROOT/azor" install-skill "$@"; }
	add_agent() { printf '#!/bin/sh\nexit 1\n' >"$H/bin/$1"; chmod +x "$H/bin/$1"; }
	setup no_agents
	check "installation succeeds without either agent" install_detected
	check "no Claude Code directory when neither agent is found" test ! -e "$H/.claude"
	check "no Codex directory when neither agent is found" test ! -e "$H/.agents"

	setup skill_claude
	add_agent claude
	local o; o=$(install_detected)
	check "the Claude Code skill file is installed" cmp -s "$H/.claude/skills/azor/SKILL.md" claude/azor/SKILL.md
	check "only Claude Code gets a skill when Codex is absent" test ! -e "$H/.agents"
	check "a second run changes nothing" grep -q 'up to date' <<<"$(install_detected)"
	local hook; hook=$(sed -n '/"hooks": {/,/} ] } ] }/p' <<<"$o")
	check "the printed hook is valid JSON with the full path" python3 -c "import json,sys; h=json.loads('{'+sys.argv[1]+'}'); c=h['hooks']['SessionStart'][0]['hooks'][0]['command']; assert c.startswith('\"/') and c.endswith('brief 2>/dev/null || true'), c" "$hook"
	check "settings.json is not created" test ! -e "$H/.claude/settings.json"

	setup skill_codex
	add_agent codex
	check "the Codex-only installation succeeds" install_detected
	check "the Codex skill file is installed" cmp -s "$H/.agents/skills/azor/SKILL.md" claude/azor/SKILL.md
	check "only Codex gets a skill when Claude Code is absent" test ! -e "$H/.claude"
	check "Codex configuration is not created" test ! -e "$H/.codex/config.toml"
	printf '\nold instructions\n' >>"$H/.agents/skills/azor/SKILL.md"
	check "an older managed Codex skill can be updated" install_detected
	check "the updated Codex skill matches the bundle" cmp -s "$H/.agents/skills/azor/SKILL.md" claude/azor/SKILL.md

	setup skill_both
	add_agent claude; add_agent codex
	check "installation succeeds with both agents" install_detected
	check "Claude Code gets its own copy" cmp -s "$H/.claude/skills/azor/SKILL.md" claude/azor/SKILL.md
	check "Codex gets its own copy" cmp -s "$H/.agents/skills/azor/SKILL.md" claude/azor/SKILL.md
	check "the two files are independent" test ! "$H/.claude/skills/azor/SKILL.md" -ef "$H/.agents/skills/azor/SKILL.md"
	local custom=$'---\nname: azor\n---\nLocally managed instructions.'
	printf '%s\n' "$custom" >"$H/.agents/skills/azor/SKILL.md"
	if o=$(install_detected 2>&1); then bad "an independently managed Codex skill is skipped"
	else check "an independently managed Codex skill is skipped" grep -q 'managed separately' <<<"$o"; fi
	check "a local Codex skill stays intact" test "$(cat "$H/.agents/skills/azor/SKILL.md")" = "$custom"

	setup skill_explicit
	check "explicit selection works regardless of PATH" install_detected codex
	check "explicit Codex selection installs the skill" cmp -s "$H/.agents/skills/azor/SKILL.md" claude/azor/SKILL.md
}

json_ok() { python3 -c "import json,sys; d=json.load(sys.stdin); assert d['azor_json']==1 and d['kind']=='$1', d.get('kind'); $2"; }

scenario_mark() {
	echo "== manual marks save snapshots and appear in the timeline"
	setup mark
	local output
	if output=$(az mark 2>&1); then bad "a stopped daemon cannot confirm a mark"
	else check "a stopped daemon cannot confirm a mark" grep -q 'cannot reach the daemon' <<<"$output"; fi
	start
	if output=$(az mark); then check "mark confirms the saved snapshot" grep -q 'Incident marked .*snapshot saved' <<<"$output"
	else bad "mark confirms the saved snapshot"; fi
	check "events lists the manual marker" has 'MARK +incident marked and snapshot saved'
	check "the latest snapshot was taken for the manual mark" latest_has 'cause: manual incident'
	az json events 1h | json_ok events "assert sum(e['kind']=='mark' for e in d['data']) == 1"; [ $? -eq 0 ] && ok "JSON events lists the marker once" || bad "JSON events lists the marker once"
	az json snapshots 1h | json_ok snapshots "assert len(d['data']) == 1 and d['data'][0]['key']=='manual incident'"; [ $? -eq 0 ] && ok "JSON snapshots lists the snapshot once" || bad "JSON snapshots lists the snapshot once"
	killd
	start
	check "mark works after the daemon recovers from an interruption" az mark
	stopd
	check "both marks remain in the history" test "$(count 'MARK +incident marked')" = 2

	MODULES="cpu, memory" setup mark_disabled; start
	if output=$(az mark 2>&1); then bad "mark honours the disabled snapshots module"
	else check "mark honours the disabled snapshots module" grep -q 'snapshots are disabled' <<<"$output"; fi
	check "a rejected mark stays out of the history" test "$(count 'MARK +incident marked')" = 0
	stopd

	EXTRA=$'sample = 15s\ninterval = 1m' setup mark_cold
	start "mark socket" test -S "$H/run/azor/mark.sock"
	check "a mark works before the first periodic sample" az mark
	az json snapshots 1h | json_ok snapshots "assert len(d['data']) == 1 and {'cpu', 'mem'} <= d['data'][0].get('avg', {}).keys()"; [ $? -eq 0 ] && ok "the startup snapshot has CPU and RAM readings" || bad "the startup snapshot has CPU and RAM readings"
	check "the periodic sampler has not written yet" test "$(az export 1h | grep -c '"type":"sample"')" -eq 0
	stopd
}

scenario_json() {
	echo "== JSON views and export"
	setup json; start; sleep 6
	az json now | json_ok now "assert 'cpu' in d['data']['values']"; [ $? -eq 0 ] && ok "now has the CPU value" || bad "now has the CPU value"
	az json events 1h | json_ok events "assert any(e['kind']=='start' for e in d['data'])"; [ $? -eq 0 ] && ok "events lists the start" || bad "events lists the start"
	az json health | json_ok health "assert 'problems' in d['data'] and 'not_available' in d['data']"; [ $? -eq 0 ] && ok "health has checks and problems" || bad "health has checks and problems"
	stopd
	local n; n=$(az export 1h | python3 -c "import json,sys; print(sum(1 for l in sys.stdin if json.loads(l)))")
	check "export gives one JSON object per line ($n)" test "${n:-0}" -ge 3
	check "a bad view is an error" sh -c "! env XDG_STATE_HOME='$H/state' '$ROOT/azor' json nonsense"
}

scenario_incidents() {
	echo "== failures trigger one automatic snapshot, with notifications off"
	MODULES="cpu, memory, journal, snapshots" setup incidents
	cat >"$H/bin/journalctl" <<'S'
#!/bin/sh
[ "$1" = "-k" ] || exit 0
case "$*" in
*--after-cursor=reset) exit 0 ;;
*--after-cursor=old) cat "$(dirname "$0")/faults" 2>/dev/null || true ;;
*) printf '{"__CURSOR":"old","PRIORITY":"3","MESSAGE":"Out of memory: Killed process 123 (old-run)"}\n' ;;
esac
S
	chmod +x "$H/bin/journalctl"
	start
	check "an error found at startup is in the timeline" has 'old-run.*killed: out of memory'
	check "startup history triggers no snapshot" grep -q '^No snapshots' <<<"$(az snapshots)"
	cat >"$H/bin/faults.new" <<'J'
{"__CURSOR":"oom","PRIORITY":"3","MESSAGE":"Out of memory: Killed process 123 (new-run)"}
{"__CURSOR":"reset","PRIORITY":"3","MESSAGE":"amdgpu: GPU reset begin"}
J
	mv "$H/bin/faults.new" "$H/bin/faults"
	if waitfor "automatic incident snapshot" snap_has 'new-run.*GPU reset'; then
		check "the latest snapshot shows both failures" latest_has 'cause: .*new-run.*GPU reset'
	else bad "the latest snapshot shows both failures"; fi
	check "the snapshot is visible in the timeline" has 'SNAP +.*new-run.*GPU reset'
	az json snapshots 1h | json_ok snapshots "assert len(d['data']) == 1 and len(d['data'][0]['triggers']) == 2 and 'cpu' in d['data'][0]['avg']" && ok "JSON snapshots has one record with both triggers and metrics" || bad "JSON snapshots has one record with both triggers and metrics"
	az json events 1h | json_ok events "assert sum(e['kind'] == 'snapshot' for e in d['data']) == 1" && ok "JSON events has one corresponding snapshot entry" || bad "JSON events has one corresponding snapshot entry"
	stopd
}

scenario_programs() {
	echo "== programs: a watched program's start and end, in the order they happened"
	MODULES="cpu, memory, processes, programs" EXTRA="watch.processes = azorprogtest" setup programs
	cp "$(command -v sleep)" "$H/bin/azorprogtest"
	start; sleep 1.5 # it starts after the daemon: a first start does not report what already runs
	"$H/bin/azorprogtest" 60 &
	local p=$!
	waitfor "the start" has 'prog +azorprogtest started'
	kill "$p"; wait "$p" 2>/dev/null
	waitfor "the end" has 'prog +azorprogtest ended after'
	stopd
	check "the start is reported once" test "$(count 'azorprogtest started')" -eq 1
	local first; first=$(az events 1h | grep azorprogtest | head -1)
	check "the start is listed before its end" grep -q started <<<"$first"
	az json events 1h | json_ok events "assert any(e['kind']=='program' and e['new']=='started' and e['val']>0 for e in d['data'])"; [ $? -eq 0 ] && ok "JSON has the start time" || bad "JSON has the start time"
}

scenarios=("$@")
[ ${#scenarios[@]} -eq 0 ] && scenarios=(stop_start interrupted boot logout logout_lingering notify notify_problems suspend snapshot snapshot_config mark longterm space journal skill compare_raw json incidents programs)
for s in "${scenarios[@]}"; do "scenario_$s"; done
echo "passed $pass, failed $fail"
[ "$fail" -eq 0 ]
