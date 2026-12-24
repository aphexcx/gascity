#!/usr/bin/env bash
# road.sh GC CALLS: one gc-managed city of its own, its Dolt frozen with SIGSTOP, then `gc beads health` until the store
# answers or CALLS are used up. Run as an ordinary user, beside root's processes, from an empty environment.
set -uo pipefail
gc="$1" calls="$2"
home=$(mktemp -d /tmp/road.XXXXXX)
city="$home/city"
state="$city/.gc/runtime/packs/dolt/dolt-provider-state.json"
mkdir -p "$home/bin" "$city/.beads"
ln -s "$gc" "$home/bin/gc"
clean() { env -i HOME="$home" USER=agent LOGNAME=agent PATH="$home/bin:/usr/local/bin:/usr/bin:/bin" LANG=C.UTF-8 TMPDIR="$home" GC_DISABLE_USAGE_METRICS=1 "$@"; }
say() { printf '%s %s\n' "$(date -u +%H:%M:%SZ)" "$*"; }
ask() {
  if (cd "$home" && clean timeout "${1:-5}" dolt --host 127.0.0.1 --port "$(jq -r .port "$state")" --user root --password '' --no-tls sql -r csv \
    -q 'SELECT COUNT(*) FROM information_schema.SCHEMATA') >/dev/null 2>&1; then echo answers; else echo nothing; fi
}
clean git config --global user.name t
clean git config --global user.email t@example.com
clean dolt config --global --add user.name t >/dev/null
clean dolt config --global --add user.email t@example.com >/dev/null
printf '%s\n' '{"backend":"dolt","dolt_mode":"server"}' >"$city/.beads/metadata.json"
say "$(uname -r); /proc/locks $([ -e /proc/locks ] && echo there || echo ABSENT); uid $(id -u); $(clean gc version 2>&1 | head -1)"
clean gc init --template minimal --default-provider claude --skip-provider-readiness --no-start "$city" >"$home/init.out" 2>&1 || { say "init failed"; tail -20 "$home/init.out"; }
cd "$city" || exit 1
clean gc beads health >"$home/first.out" 2>&1
say "the city's first health: rc $?; the store: $(ask 20); $(jq -c '{running,pid,port}' "$state")"
for n in 1 2 3; do clean bd create "bead $n" --type task --priority 2 --silent; done >"$home/ids" 2>"$home/ids.err"
say "beads: $(tr '\n' ' ' <"$home/ids")$(tail -2 "$home/ids.err")"
pid=$(jq -r .pid "$state")
unread=0
for d in /proc/[0-9]*; do [ -d "$d" ] && ! ls "$d/fd" >/dev/null 2>&1 && unread=$((unread + 1)); done
say "processes whose open files this user cannot read: $unread"
kill -STOP "$pid"
sleep 1
say "frozen: pid $pid, state $(awk '/^State/{print $2}' "/proc/$pid/status"); the store: $(ask)"
for n in $(seq 1 "$calls"); do
  start=$(date +%s)
  clean timeout 200 gc beads health >"$home/cure.out" 2>&1
  say "gc beads health, call $n: rc $? after $(($(date +%s) - start)) s; the store: $(ask 20); $(jq -c '{running,pid,port}' "$state")"
  cut -c1-700 "$home/cure.out"
  [ "$(ask 20)" = answers ] && break
  [ "$n" = "$calls" ] || sleep 62
done
if [ -d "/proc/$pid" ]; then say "the frozen server is STILL THERE, state $(awk '/^State/{print $2}' "/proc/$pid/status")"; else say "the frozen server is gone"; fi
while read -r id; do timeout 20 env -i HOME="$home" PATH="$home/bin:/usr/local/bin:/usr/bin:/bin" bd show "$id" --json 2>/dev/null | jq -r '.[0] | "\(.id) \(.title)"' || echo "$id NOT READ"; done <"$home/ids"
echo "== gc's lines in the Dolt log"
grep -a ' gc: ' "$city/.gc/runtime/packs/dolt/dolt.log" | cut -c1-600
for p in "$pid" $(jq -r .pid "$state"); do [ "$p" -gt 1 ] 2>/dev/null && grep -aq dolt "/proc/$p/cmdline" 2>/dev/null && kill -KILL "$p"; done
exit 0
