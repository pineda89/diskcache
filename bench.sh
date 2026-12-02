#!/bin/sh
# Runs each implementation in its own container with 256 MB. The cgroup limit
# caps the page cache and the kernel's inode and dentry caches too, so the
# data no longer fits in memory. A run the kernel kills for memory is a
# result, not a failure: it gets an OOM row.
set -u
docker build -q -t diskcache-bench . >/dev/null || exit 1
header=""
for impl in diskcache naive; do
	docker rm -f diskcache-bench-run >/dev/null 2>&1
	docker run --name diskcache-bench-run --memory=256m -v diskcache-bench-data:/data \
		diskcache-bench -impl "$impl" $header "$@"
	status=$?
	if [ "$(docker inspect -f '{{.State.OOMKilled}}' diskcache-bench-run)" = true ]; then
		echo "| $impl | OOM-killed at 256 MB | | | | | | | | |"
	elif [ $status -ne 0 ]; then
		docker rm -f diskcache-bench-run >/dev/null; docker volume rm diskcache-bench-data >/dev/null; exit $status
	fi
	header="-noheader"
	docker rm -f diskcache-bench-run >/dev/null
	docker volume rm diskcache-bench-data >/dev/null
done
