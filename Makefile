BINARY  := agent-fast
VERSION ?= 0.3.0
PREFIX  ?= $(HOME)/.local/bin
LDFLAGS := -s -w -X main.Version=$(VERSION)

.PHONY: build test vet check install install-plugin clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/agent-fast

test:
	go test -race -v ./...

vet:
	go vet ./...

check: vet test

install: build
	mkdir -p "$(PREFIX)"
	install -m 755 $(BINARY) "$(PREFIX)/$(BINARY)"

install-plugin: install
	"$(PREFIX)/$(BINARY)" install-plugin --bin "$(PREFIX)/$(BINARY)"

clean:
	rm -f $(BINARY)
