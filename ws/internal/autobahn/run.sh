#!/bin/sh
set -eu

here=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../../.." && pwd)
reports=${AUTOBAHN_REPORTS:-$root/.cache/autobahn/reports}
mkdir -p "$reports"
reports=$(CDPATH='' cd -- "$reports" && pwd)
wstest=crossbario/autobahn-testsuite@sha256:519915fb568b04c9383f70a1c405ae3ff44ab9e35835b085239c258b6fac3074
run=gantry-autobahn-$$
server=$run-echo

cd "$root"
cleanup() {
	for c in $(timeout 30 docker ps -aq --filter "name=^$run-" 2>/dev/null); do
		timeout 30 docker rm -f "$c" >/dev/null 2>&1 || true
	done
	timeout 30 docker network rm "$run" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT TERM

mkdir -p .cache/autobahn
bin/go go build -o .cache/autobahn/echo ./ws/internal/autobahn
image=$(timeout 1200 docker build -q --target toolchain .)
timeout 30 docker network create "$run" >/dev/null
timeout 60 docker run -d --name "$server" --network "$run" -v "$root/.cache/autobahn:/autobahn:ro" "$image" \
	/autobahn/echo -addr 0.0.0.0:9001 >/dev/null

ready=""
for _ in $(seq 1 100); do
	if [ "$(timeout 10 docker inspect -f '{{.State.Running}}' "$server")" != true ]; then
		break
	fi
	if timeout 10 docker logs "$server" 2>&1 | grep -q 'listening on'; then
		ready=1
		break
	fi
	sleep 0.1
done
[ -n "$ready" ] || {
	echo "autobahn: the echo server didn't start listening:" >&2
	timeout 10 docker logs "$server" >&2 || true
	exit 1
}

rm -rf "$reports"
mkdir -p "$reports"

batches="core limits deflate-12 deflate-13"
cases_for() {
	case $1 in
	core) echo '"1.*", "2.*", "3.*", "4.*", "5.*", "6.*", "7.*", "10.*"' ;;
	limits) echo '"9.*"' ;;
	deflate-12) echo '"12.*"' ;;
	deflate-13) echo '"13.*"' ;;
	esac
}

run_batch() {
	name=$1
	dir=$reports/$name
	{
		timeout 1500 docker run --rm \
			--name "$run-$name" \
			--network "$run" \
			--user "$(id -u):$(id -g)" \
			-e PYTHONUNBUFFERED=1 \
			-e PYTHONPATH=/autobahn-pypy \
			-v "$here/pypy:/autobahn-pypy:ro" \
			-v "$dir:/reports" \
			"$wstest" \
			wstest -m fuzzingclient -s /reports/fuzzingclient.json && status=0 || status=$?
		echo "$status" >"$dir/wstest.exit"
	} 2>&1 | awk -v prefix="[$name] " '{ print prefix $0; fflush() }'
}

batch_pids=""
for name in $batches; do
	dir=$reports/$name
	mkdir -p "$dir"
	sed -e "s|\"cases\": \[\"\*\"\]|\"cases\": [$(cases_for "$name")]|" -e "s|ws://echo:9001|ws://$server:9001|" "$here/fuzzingclient.json" >"$dir/fuzzingclient.json"
	echo "autobahn: batch $name: cases $(cases_for "$name")"
	run_batch "$name" &
	batch_pids="$batch_pids $!"
done
for pid in $batch_pids; do
	wait "$pid" || true
done

if [ "$(timeout 10 docker inspect -f '{{.State.Running}}' "$server")" != true ]; then
	echo "autobahn: the echo server exited during the run:" >&2
	timeout 10 docker logs "$server" >&2 || true
	exit 1
fi

failed=""
for name in $batches; do
	status=$(cat "$reports/$name/wstest.exit" 2>/dev/null || echo missing)
	if [ "$status" != 0 ]; then
		echo "autobahn: batch $name: wstest exited $status" >&2
		failed="$failed $name"
		continue
	fi
	echo "autobahn: batch $name:"
	timeout 60 docker run --rm -v "$root/.cache/autobahn:/autobahn:ro" -v "$reports:/reports:ro" "$image" \
		/autobahn/echo -check "/reports/$name/servers/index.json" -exclude "${AUTOBAHN_EXCLUDE:-}" || failed="$failed $name"
done

if [ -n "$failed" ]; then
	echo "autobahn: failed batches:$failed" >&2
	exit 1
fi
