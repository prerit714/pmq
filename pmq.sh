#!/bin/sh
# pmq.sh - run commands on the host through pmq, using nothing but sh.
#
# The pmq daemon writes this file into its folder. Call it from wherever that
# folder is visible (for example inside a sandbox):
#
#   sh .pmq/pmq.sh run [options] 'command'    run, wait, print output, exit with its code
#   sh .pmq/pmq.sh start [options] 'command'  start in the background, print its id
#   sh .pmq/pmq.sh wait ID                    wait for ID, print output, exit with its code
#   sh .pmq/pmq.sh output ID                  print what ID has written so far
#   sh .pmq/pmq.sh cancel ID                  stop ID
#   sh .pmq/pmq.sh status                     is the daemon alive, what is running
#   sh .pmq/pmq.sh clean [force]              archive the queue and start fresh
#
# options:  -t TIMEOUT (e.g. 90s, 10m)   -d DIR (working directory)   -i ID
#
# Exit code: the command's own; 124 timeout; 125 cancelled, rejected or
# interrupted; 126 pmq itself failed (daemon not running, bad usage).
# Output over 64 KiB is cut to its start and end; `output ID` prints all of it.

dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd) || exit 126
tab=$(printf '\t')
cr=$(printf '\r')

die() { echo "pmq.sh: $*" >&2; exit 126; }

# esc STRING: STRING as the inside of a JSON string.
esc() {
	printf '%s' "$1" |
		sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e "s/$tab/\\\\t/g" -e "s/$cr/\\\\r/g" |
		awk 'BEGIN { ORS = "" } NR > 1 { print "\\n" } { print }'
}

heartbeat() { grep '"heartbeat"' "$dir/status.json" 2>/dev/null; }

alive() {
	grep -q '"state": "running"' "$dir/status.json" 2>/dev/null ||
		die "the pmq daemon is not running; ask the user to start 'pmq' on the host"
}

newid() { echo "sh-$(date +%s)-$$"; }

# submit JSON-LINE: one write of one line.
submit() { printf '%s\n' "$1" >>"$dir/inbox.jsonl" || die "cannot write the inbox"; }

# field NAME FILE: a number or a simple string field of a result file.
field() { sed -n "s/.*\"$1\":\"\\{0,1\\}\\([a-z0-9-]*\\).*/\\1/p" "$2" | head -n 1; }

# message FILE: the "output" text of a result file, unescaped. For pmq's own
# short messages; command output is read from the .log file instead.
message() {
	awk '{
		i = index($0, "\"output\":\"")
		if (!i) exit
		s = substr($0, i + 10)
		out = ""
		while (length(s)) {
			c = substr(s, 1, 1)
			if (c == "\"") break
			if (c == "\\") {
				c = substr(s, 2, 1)
				if (c == "n") c = "\n"
				else if (c == "t") c = "\t"
				else if (c == "r") c = "\r"
				s = substr(s, 2)
			}
			out = out c
			s = substr(s, 2)
		}
		printf "%s", out
	}' "$1"
}

# await ID: block until ID has a result. Gives up if the daemon dies.
await() {
	n=0
	beat=$(heartbeat)
	while [ ! -f "$dir/jobs/$1.json" ]; do
		sleep 0.2 2>/dev/null || sleep 1
		n=$((n + 1))
		if [ $((n % 50)) -eq 0 ]; then
			now=$(heartbeat)
			[ "$now" != "$beat" ] || die "the pmq daemon stopped responding while '$1' was waiting"
			beat=$now
			alive
		fi
	done
}

# show ID: print the output of ID, bounded.
show() {
	log="$dir/jobs/$1.log"
	[ -f "$log" ] || return 0
	size=$(wc -c <"$log" | tr -d ' ')
	if [ "$size" -le 65536 ]; then
		cat "$log"
	else
		head -c 16384 "$log"
		printf '\n[pmq: %s bytes dropped here; full output in jobs/%s.log]\n' $((size - 65536)) "$1"
		tail -c 49152 "$log"
	fi
}

# finish ID: print the output of a finished ID and exit like it did.
finish() {
	res="$dir/jobs/$1.json"
	status=$(field status "$res")
	code=$(field exit "$res")
	if [ -f "$dir/jobs/$1.log" ]; then
		show "$1"
	else
		# No command ran (bad options, cancelled early): show pmq's message.
		message "$res" >&2
	fi
	case $status in
	done) exit 0 ;;
	failed)
		[ "$code" -gt 0 ] 2>/dev/null && exit "$code"
		exit 126
		;;
	timeout)
		echo "pmq.sh: '$1' hit its time limit and was killed" >&2
		exit 124
		;;
	*)
		echo "pmq.sh: '$1' was $status" >&2
		exit 125
		;;
	esac
}

cmd=${1:-}
[ $# -gt 0 ] && shift

case $cmd in
run | start)
	id= timeout= cwd=
	while [ $# -gt 1 ]; do
		case $1 in
		-t) timeout=$2 ;;
		-d) cwd=$2 ;;
		-i) id=$2 ;;
		*) break ;;
		esac
		shift 2
	done
	[ $# -eq 1 ] || die "usage: pmq.sh $cmd [-t TIMEOUT] [-d DIR] [-i ID] 'command'"
	alive
	[ -n "$id" ] || id=$(newid)
	case $id in
	*[!a-z0-9._-]* | [._-]*) die "id '$id' must be lower-case letters, digits, '.', '_' or '-'" ;;
	esac
	line="{\"id\":\"$id\",\"cmd\":\"$(esc "$1")\""
	[ -z "$timeout" ] || line="$line,\"timeout\":\"$(esc "$timeout")\""
	[ -z "$cwd" ] || line="$line,\"cwd\":\"$(esc "$cwd")\""
	[ "$cmd" = run ] || line="$line,\"bg\":true"
	submit "$line}"
	if [ "$cmd" = start ]; then
		echo "$id"
		exit 0
	fi
	await "$id"
	finish "$id"
	;;
wait)
	[ $# -eq 1 ] || die "usage: pmq.sh wait ID"
	alive
	await "$1"
	finish "$1"
	;;
output)
	[ $# -eq 1 ] || die "usage: pmq.sh output ID"
	[ -f "$dir/jobs/$1.log" ] || die "no output for '$1'"
	cat "$dir/jobs/$1.log"
	;;
cancel)
	[ $# -eq 1 ] || die "usage: pmq.sh cancel ID"
	alive
	id="cancel-$(newid)"
	submit "{\"id\":\"$id\",\"cancel\":\"$(esc "$1")\"}"
	await "$id"
	message "$dir/jobs/$id.json" | sed 's/^pmq: //'
	[ "$(field status "$dir/jobs/$id.json")" = done ]
	;;
clean)
	alive
	id="clean-$(newid)"
	force=
	[ "${1:-}" != force ] || force=',"force":true'
	submit "{\"id\":\"$id\",\"clean\":true$force}"
	await "$id"
	message "$dir/jobs/$id.json" | sed 's/^pmq: //'
	[ "$(field status "$dir/jobs/$id.json")" = done ]
	;;
status)
	alive
	cat "$dir/status.json"
	;;
*)
	sed -n '2,/^$/s/^# \{0,1\}//p' "$0"
	[ "$cmd" = help ] || exit 126
	;;
esac
