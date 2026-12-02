# The benchmark runs in a container with 256 MB: the cgroup limit also caps
# the page cache, so the data no longer fits in memory and reads hit the disk.
# The data lives in a Docker volume (ext4 inside the VM), not in a bind mount.
ARGS ?=

.PHONY: test bench

test:
	go test -race ./...

bench:
	docker build -t diskcache-bench .
	docker run --rm --memory=256m -v diskcache-bench-data:/data diskcache-bench $(ARGS); \
	status=$$?; docker volume rm diskcache-bench-data >/dev/null; exit $$status
