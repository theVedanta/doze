VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/theVedanta/lidless/internal/proto.Version=$(VERSION)
TARGETS := darwin-amd64 darwin-arm64 linux-amd64 linux-arm64

.PHONY: dist test lint install

dist:
	@mkdir -p dist
	@for t in $(TARGETS); do \
		os=$${t%-*}; arch=$${t#*-}; \
		echo "building dist/lidless-$$t"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/lidless-$$t ./cmd/lidless || exit 1; \
	done

test:
	go test ./...

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...

# installs the laptop binary plus the linux builds `lidless setup` / `lidless upgrade` ship to the board
install:
	@mkdir -p $(HOME)/.local/bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(HOME)/.local/bin/lidless.new ./cmd/lidless
	@# mv gives a new inode; overwriting a signed binary in place gets it SIGKILLed on macOS
	mv -f $(HOME)/.local/bin/lidless.new $(HOME)/.local/bin/lidless
	@for a in arm64 amd64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$a go build -trimpath -ldflags "$(LDFLAGS)" -o $(HOME)/.local/bin/lidless-linux-$$a.new ./cmd/lidless && \
		mv -f $(HOME)/.local/bin/lidless-linux-$$a.new $(HOME)/.local/bin/lidless-linux-$$a || exit 1; \
	done
	@echo "installed $(HOME)/.local/bin/lidless (+ lidless-linux-{arm64,amd64} for the board)"
