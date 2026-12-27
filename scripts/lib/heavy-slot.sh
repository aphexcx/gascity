#!/usr/bin/env bash
# heavy-slot.sh: a whole Go run waits its turn for this Mac.
#
# A Mac that many lanes share can have one queue for the heavy runs of all its
# repositories, kept by a tool outside this one. A build of gc, a whole-module
# vet, a lint, a test suite or a shard of one, and the Go part of both Git
# hooks go through it. TESTING.md has the list. These ask: GNUmakefile for the
# Make targets, .githooks for the hooks, and each runner that a lane can start
# directly: scripts/test-local-parallel, scripts/test-go-test-shard and
# scripts/test-integration-shard.
#
# The setting is `git config gascity.heavySlotTool`:
#   an absolute path   the tool. It is called as
#                      TOOL run --ticket ID --minutes N -- CMD...
#                      waits, runs CMD, and ends with CMD's result. What it says
#                      goes to stderr, each line as "heavy-slot: [TIME DATE] ...":
#                      "N ahead of you" or "you are the first in line" when a
#                      run has to wait, and "slot N is yours" when it has one.
#   none               this Mac has no such tool. The push gate of
#                      scripts/push-gate-lock-lib.sh stays in force.
# A Mac without the setting refuses to run: two queues that do not know each
# other are what this replaces. Other systems and hosted CI need no setting and
# take no slot.
#
# GC_HEAVY_SLOT is the answer, for everything that a run starts: `held` or
# `none`. Only this file sets it. TEST_ENV and the runners hand it through their
# `env -i`, so nothing below them asks again. Two runs that each hold a slot and
# wait for a second one would wait for ever. The tests see it too: `held` below a
# run that has a slot, `none` everywhere else. Nothing else in their environment
# depends on the queue.
#
# Works with bash 3.2, as its callers do. Tests: scripts/heavy_slot_test.go,
# scripts/heavy_slot_wait_test.go and scripts/heavy_slot_resume_test.go.

# EX_CONFIG of sysexits.h. The tool ends with 64, 70 and 75 when nothing ran.
GC_HEAVY_SLOT_UNSET=78

gc_heavy_slot_refuse() {
  echo "heavy-slot: nothing ran: $1" >&2
  exit "$GC_HEAVY_SLOT_UNSET"
}

# gc_heavy_slot_enter MINUTES CMD [ARG...]
#
# Returns when the caller can go on by itself: it has a slot already, or none
# is needed here. Otherwise the caller becomes the tool, which runs CMD in a
# slot. CMD is what the tool knows the run by, so it must read the same when a
# lane asks again after its shell ended: no temporary names. The tool ends a
# run that names 10 minutes or less, so name more.
gc_heavy_slot_enter() {
  gc_heavy_slot_find "$1"
  shift
  [ "${#gc_heavy_slot_ask[@]}" -eq 0 ] || exec "${gc_heavy_slot_ask[@]}" "$@"
}

# gc_heavy_slot_find MINUTES
#
# The first half of gc_heavy_slot_enter, for a caller with something to do
# before it waits. Sets gc_heavy_slot_ask to the words that start the tool, up
# to its `--`, or to nothing when the caller can go on by itself.
gc_heavy_slot_find() {
  local minutes="$1" tool ticket lane=()
  gc_heavy_slot_ask=()
  [ -z "${GC_HEAVY_SLOT-}" ] || return 0
  if [ "${GITHUB_ACTIONS-}" = true ] || [ "$(uname -s)" != Darwin ]; then
    export GC_HEAVY_SLOT=none
    return 0
  fi

  tool="$(git config --path --get gascity.heavySlotTool)" || [ $? -eq 1 ] ||
    gc_heavy_slot_refuse "git config gascity.heavySlotTool cannot be read"
  case "$tool" in
    none)
      export GC_HEAVY_SLOT=none
      return 0
      ;;
    '')
      gc_heavy_slot_refuse "this Mac does not say where its heavy-slot tool is. Set it with: git config --global gascity.heavySlotTool PATH (or the word none, where there is no such tool)"
      ;;
    /*) ;;
    *) gc_heavy_slot_refuse "gascity.heavySlotTool is not an absolute path: $tool" ;;
  esac
  if [ ! -f "$tool" ] || [ ! -x "$tool" ]; then
    gc_heavy_slot_refuse "gascity.heavySlotTool names a tool that is not there or cannot run: $tool"
  fi

  if ! gc_heavy_slot_above "$tool"; then
    ticket="$(gc_heavy_slot_ticket)"
    [ -n "$ticket" ] ||
      gc_heavy_slot_refuse "neither the branch nor the session names the ticket of this run. Set it with: export GC_HEAVY_SLOT_TICKET=ID"
    # The tool takes the lane's name from these two. A plain shell has none.
    [ -n "${GC_TEMPLATE-}${GC_AGENT-}" ] || lane=(--lane "$(id -un)")
    gc_heavy_slot_ask=("$tool" run --ticket "$ticket" --minutes "$minutes" ${lane[@]+"${lane[@]}"} --)
  fi
  # The push gate would be a second queue to wait in while holding this one.
  export GC_HEAVY_SLOT=held GC_PUSH_GATE_NO_CAP=1
}

# gc_heavy_slot_place LINE: the place in the queue, counted from 1, when LINE is
# the one by which the tool says that a run has to wait, and 0 when it says that
# the run has its slot. Else nothing: other lines quote commands of the lanes.
gc_heavy_slot_place() {
  local said='^heavy-slot: ([0-9:]+Z [0-9/]+ )?'
  local ahead="$said([0-9]+) ahead of you\$" first="${said}you are the first in line\$" yours="${said}slot [0-9]+ is yours"
  if [[ $1 =~ $ahead ]]; then
    echo $((BASH_REMATCH[2] + 1))
  elif [[ $1 =~ $first ]]; then
    echo 1
  elif [[ $1 =~ $yours ]]; then
    echo 0
  fi
}

# True when TOOL started this run, however far up: a lane took the slot by hand
# and its script cleared the environment on the way. The process table knows.
gc_heavy_slot_above() {
  local table
  table="$(ps -A -ww -o pid=,ppid=,command=)" ||
    gc_heavy_slot_refuse "ps does not say whether this run has a slot already"
  awk -v pid="$$" -v tool="${1##*/}" '
    {
      parent[$1] = $2
      # The command itself: "TOOL run ...", or an interpreter with it. A shell
      # whose text only mentions the tool holds nothing.
      word = 3
      if ($word ~ /(^|\/)([Pp]ython[0-9.]*|bash)$/)
        for (word++; $word ~ /^-/; word++);
      count = split($word, path, "/")
      holds[$1] = path[count] == tool && $(word + 1) == "run"
    }
    END {
      for (pid = parent[pid]; pid > 1; pid = parent[pid])
        if (holds[pid]) exit 0
      exit 1
    }
  ' <<<"$table"
}

# Print the ticket of this run, or nothing. The branch says what a lane works
# on now, the lane's bead what it was started for. An ID counts only with the
# prefix of this repository's beads: `fix-queue` has the shape of one too.
gc_heavy_slot_ticket() {
  local branch common dir prefix pattern
  if [ -n "${GC_HEAVY_SLOT_TICKET-}" ]; then
    printf '%s\n' "$GC_HEAVY_SLOT_TICKET"
    return 0
  fi
  branch="$(git symbolic-ref --quiet --short HEAD || true)"
  common="$(git rev-parse --git-common-dir)"
  for dir in "$common/../.beads" "${BEADS_DIR-}"; do
    [ -f "$dir/config.yaml" ] || continue
    prefix="$(sed -n -E "s/^issue[_-]prefix:[[:space:]]*[\"']?([A-Za-z0-9_-]+).*/\1/p" "$dir/config.yaml" | head -n 1)"
    [ -n "$prefix" ] || continue
    pattern="(^|[^[:alnum:]])(${prefix}-[a-z0-9]+(\.[0-9]+)*)([^[:alnum:]]|\$)"
    if [[ $branch =~ $pattern ]]; then
      printf '%s\n' "${BASH_REMATCH[2]}"
      return 0
    fi
  done
  printf '%s\n' "${GC_WORKTREE_BEAD_ID-}"
}
