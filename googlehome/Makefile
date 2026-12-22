# The Rust static library (ghome/) is built first; cgo links .build/libghome.a.
# Cargo chooses its own target directory, so the archive is copied from there.
CARGO_TARGET := $(shell cd ghome && cargo metadata --format-version 1 --no-deps 2>/dev/null | sed -n 's/.*"target_directory":"\([^"]*\)".*/\1/p')

# The archive and the system libraries it needs (rustc --print
# native-static-libs), passed in the environment because the go command
# refuses an archive with LLVM bitcode named in a #cgo directive (see
# ghome.go). --exclude-libs keeps the Rust symbols out of the plugin's dynamic
# symbol table.
ifeq ($(shell uname -s),Darwin)
export CGO_LDFLAGS := -L$(CURDIR)/.build -lghome -liconv -lm
else
export CGO_LDFLAGS := -L$(CURDIR)/.build -lghome -lgcc_s -lutil -lrt -lpthread -lm -ldl -lc -Wl,--exclude-libs,ALL
endif

.PHONY: rust test build

rust:
	cd ghome && cargo build --release --locked --lib
	mkdir -p .build
	cp "$(CARGO_TARGET)/release/libghome.a" .build/libghome.a

test: rust
	cd ghome && cargo fmt --check && cargo clippy --locked --all-targets -- -D warnings && cargo test --locked
	go vet .
	go test -mod=readonly -race ./... ../framework/...

build: rust
	mkdir -p dist
	CGO_ENABLED=1 go build -mod=readonly -buildvcs=false -trimpath -buildmode=c-shared -ldflags="-s -w" -o dist/cliproxyapi-googlehome.so .
