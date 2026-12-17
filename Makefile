GO ?= go
DIST := dist/
BIN := $(DIST)/nereus
ADDR ?= 127.0.0.1:7333
DATA ?= /tmp/nereus-check

# Everything that changes the binary: non-test sources, the embedded
# templates and static assets and migrations, and the module files.
# make's wildcards do not recurse the way they look, so find does the
# walking; the tree is small enough to re-walk on every invocation.
PREREQS := $(shell find cmd internal -name '*.go' ! -name '*_test.go'; \
	find internal/web/templates internal/web/static internal/store/migrations -type f; \
	echo go.mod go.sum)

$(BIN): $(PREREQS)
	mkdir -p $(DIST)
	$(GO) build -o $@ ./cmd/nereus

.PHONY: run test
run: $(BIN)
	$(BIN) serve --addr $(ADDR) --data-dir $(DATA) --env-file .env

test:
	$(GO) test ./...
