PLUGINS := jetbrains make gemini-free claude-voice github-actions library maps oebb moodle hub mail google googlehome matrix
# Plugins that link a Rust static library. `go test ./...` cannot link them
# before their own Makefile has built it, so they are tested through it.
RUST_PLUGINS := googlehome matrix

.PHONY: test build

test:
	go test -mod=readonly -race $$(go list ./... | grep -v -E '/(googlehome|matrix)(/|$$)')
	@set -e; for plugin in $(RUST_PLUGINS); do $(MAKE) -C $$plugin test; done

build:
	@set -e; for plugin in $(PLUGINS); do $(MAKE) -C $$plugin $@; done
