#!/bin/bash
# Check that stopping fakemachine, or a program using it such as debos, with
# a signal stops the machine and cleans up after it, and that the program is
# then stopped by the same signal.
#
# Usage: tests/signal-cleanup.sh [COMMAND...]
#
# COMMAND must start a machine which runs until it is stopped. It defaults to
#   ./fakemachine --scratchsize=1G -- sleep 3600
# Debos can be checked with, for example:
#   tests/signal-cleanup.sh debos --scratchsize=1G sleep.yaml
# where sleep.yaml runs "sleep 3600" in the machine.
#
# Each case runs COMMAND in its own empty directory, which is also its TMPDIR,
# so that the machine's temporary directory and any on-disk scratch file (put
# in the working directory by default) are both made there. A case fails if
# COMMAND is not stopped by the signal, or if a process mentioning that
# directory, such as qemu, or anything in it is left behind. For SIGKILL,
# which can't be caught, the machine's temporary directory with its result
# file may be left behind.

set -u
set -m # give each case its own process group, with SIGINT not ignored

if [ $# -eq 0 ]; then
	set -- ./fakemachine --scratchsize=1G -- sleep 3600
fi

# COMMAND runs in another directory, so make paths in it absolute
cmd=()
for arg; do
	if [ -e "$arg" ]; then
		arg=$(realpath "$arg")
	fi
	cmd+=("$arg")
done

top=$(mktemp -d "${TMPDIR:-/tmp}/signal-cleanup.XXXXXX")
failed=0

# Processes, other than this script's, whose command line mentions $1
procs_mentioning() {
	pgrep -f -- "$1" | grep -vx "$$" || true
}

# Start COMMAND in the background as case $1; mode $2 is "nohup" to run it
# under nohup. Sets pid, dir and log.
start() {
	dir=$top/$1/work
	log=$top/$1/log
	mkdir -p "$dir"
	# Keep qemu, which reads its stdin, off the terminal
	if [ "${2:-}" = nohup ]; then
		(cd "$dir" && TMPDIR=$dir exec nohup "${cmd[@]}") </dev/null >"$log" 2>&1 &
	else
		(cd "$dir" && TMPDIR=$dir exec "${cmd[@]}") </dev/null >"$log" 2>&1 &
	fi
	pid=$!
}

# Wait for the machine of the current case to start
wait_machine() {
	for _ in $(seq 240); do
		if procs_mentioning "$dir/" | grep -vqx "$pid"; then
			sleep 3 # let it boot
			return 0
		fi
		sleep 0.5
	done
	return 1
}

# Fail case $1 as its machine did not start, and stop COMMAND so it can't
# start one later
not_started() {
	echo "FAIL: $1 (machine did not start)"
	failed=1
	kill -KILL -- -"$pid" 2>/dev/null
	wait "$pid" 2>/dev/null
}

# Wait for COMMAND to exit, then check that it was stopped by signal $2 and
# that nothing was left behind
finish() {
	local name=$1 sig=$2 status want left procs=() result=PASS reasons=()

	(sleep 60 && kill -KILL "$pid" 2>/dev/null) &
	local watchdog=$!
	wait "$pid" 2>/dev/null
	status=$?
	kill "$watchdog" 2>/dev/null
	wait "$watchdog" 2>/dev/null
	# Give the machine's processes time to exit
	for _ in $(seq 20); do
		[ -z "$(procs_mentioning "$dir/")" ] && break
		sleep 0.5
	done

	want=$((128 + $(kill -l "$sig")))
	[ "$status" -eq "$want" ] || reasons+=("exit status $status, not $want")
	mapfile -t procs < <(procs_mentioning "$dir/")
	[ ${#procs[@]} -eq 0 ] || reasons+=("processes left: ${procs[*]}")
	if [ "$sig" = KILL ]; then
		left=$(find "$dir" -mindepth 1 -not -name 'fakemachine-*' \
			-not -path "$dir/fakemachine-*/result" -printf '%P ')
	else
		left=$(find "$dir" -mindepth 1 -maxdepth 1 -printf '%f ')
	fi
	[ -z "$left" ] || reasons+=("files left: ${left% }")

	if [ ${#reasons[@]} -gt 0 ]; then
		result=FAIL
		failed=1
	fi
	printf '%s: %s' "$result" "$name"
	[ ${#reasons[@]} -eq 0 ] || printf ' (%s)' "$(IFS=';'; echo "${reasons[*]}")"
	echo
	if [ "$result" = FAIL ]; then
		# awk ends each line, even a last one without a newline
		tail -n 5 "$log" | awk '{ print "    " $0 }'
	fi

	# Don't leave anything running for the next case
	[ ${#procs[@]} -eq 0 ] || kill -KILL "${procs[@]}" 2>/dev/null
}

for sig in TERM HUP INT KILL; do
	name="SIG$sig while the machine runs"
	start "running-$sig"
	if ! wait_machine; then
		not_started "$name"
		continue
	fi
	kill -"$sig" "$pid"
	finish "$name" "$sig"
done

name="SIGINT to the process group while the machine runs, as for Ctrl-C"
start ctrl-c
if wait_machine; then
	kill -INT -- -"$pid"
	finish "$name" INT
else
	not_started "$name"
fi

name="SIGTERM before the machine starts"
start early
# Wait for the subshell to exec COMMAND, so the signal reaches it
for _ in $(seq 200); do
	[ "$(readlink "/proc/$pid/exe")" = "$(readlink -f "$BASH")" ] || break
	sleep 0.01
done
kill -TERM "$pid"
finish "$name" TERM

name="SIGHUP ignored under nohup, then SIGTERM"
start nohup nohup
if wait_machine; then
	kill -HUP "$pid"
	sleep 3
	if ! kill -0 "$pid" 2>/dev/null; then
		echo "FAIL: $name (stopped by SIGHUP)"
		failed=1
	fi
	kill -TERM "$pid"
	finish "$name" TERM
else
	not_started "$name"
fi

rm -rf "$top"
exit $failed
