# The Rust library (matrix-mcp's Matrix client and tools) is built first and
# copied to rust/lib/. Go links it through $CGO_LDFLAGS: the go command
# refuses archives named in #cgo LDFLAGS that carry LLVM bitcode, as Rust's
# prebuilt standard library does, but does not check the environment.
RUST_LIB := rust/lib/libcliproxyapi_matrix.a
CGO_LDFLAGS := $(CURDIR)/$(RUST_LIB)
# On macOS, ld64 warns about every object the C code in the Rust crates was
# built for a newer SDK than Go links for, and about the archive listed for
# both cgo packages; neither matters.
ifeq ($(shell uname -s),Darwin)
CGO_LDFLAGS += -Wl,-w
endif
export CGO_LDFLAGS

.PHONY: test build rust

rust:
	cd rust && cargo build --release --locked
	mkdir -p rust/lib
	cp "$$(cd rust && cargo metadata --format-version 1 --no-deps | sed -n 's/.*"target_directory":"\([^"]*\)".*/\1/p')/release/libcliproxyapi_matrix.a" $(RUST_LIB)

test: rust
	cd rust && cargo test --release --locked --lib
	go test -mod=readonly -race ./... ../framework/...

build: rust
	mkdir -p dist
	CGO_ENABLED=1 go build -mod=readonly -buildvcs=false -trimpath -buildmode=c-shared -ldflags="-s -w" -o dist/cliproxyapi-matrix.so .
