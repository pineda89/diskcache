# The benchmark runs each implementation in a container with 256 MB, its data
# in a Docker volume (ext4 inside the VM), not in a bind mount. See bench.sh.
ARGS ?=

.PHONY: test bench

test:
	go test -race ./...

bench:
	./bench.sh $(ARGS)
