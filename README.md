# diskcache

A single-process cache in Go that keeps payloads on disk, one file per hour
instead of one per key, and keeps its index on disk too. In memory it holds
about 2.5 bytes per key: a Bloom filter and the first hash of every 4 KiB
index block.

```sh
make test    # go test -race ./...
make bench   # benchmark against a file-per-key baseline, in Docker with 256 MB
make bench ARGS="-keys 200000 -value 512"
```

How it works and why: [docs/design.md](docs/design.md).
