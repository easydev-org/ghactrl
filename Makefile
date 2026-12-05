# ghactrl - one module, three binaries, one shared protocol.
#
#   ghactrl-server  the relay (behind Cloudflare)
#   ghactrl-agent   inside the runner: connects with a grant id, runs what it is sent
#   ghactrl-cli     the operator: register / dispatch (mints the one-time key) / operator / serve
#
# All STATIC (CGO off): one file, no libc, runs anywhere Go does.

GO      ?= go
GOFLAGS ?= -trimpath -ldflags "-s -w"
OUT     ?= dist
PLATFORMS ?= linux/amd64

.PHONY: all proto build clean
all: build

# regenerate the protobuf Go code (build does NOT need protoc: gen/ is committed)
proto:
	protoc --go_out=. --go_opt=module=github.com/easydev-org/ghactrl protocol/ghactrl.proto

build:
	@mkdir -p $(OUT)
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  for b in server agent cli; do \
	    echo "  $$os/$$arch ghactrl-$$b"; \
	    CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS) \
	      -o $(OUT)/ghactrl-$$b-$$os-$$arch ./cmd/$$b || exit 1; \
	  done; \
	done
	@cp $(OUT)/ghactrl-server-linux-amd64 $(OUT)/ghactrl-server 2>/dev/null || true

clean:
	rm -rf $(OUT)
