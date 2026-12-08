# ghactrl - one module, three binaries, one shared protocol.
#
#   ghactrl-server  the relay (behind Cloudflare)          - one platform: linux/amd64 (the box)
#   ghactrl-agent   inside the runner: connects with a grant id, runs what it is sent
#                                                            - EVERY runner platform (linux/darwin/windows, amd64/arm64)
#   ghactrl-cli     the operator: register / dispatch / operator
#                                                            - the operator's platform
#
# All STATIC (CGO off): one file, no libc, runs anywhere Go does.

GO        ?= go
GOFLAGS   ?= -trimpath -ldflags "-s -w"
OUT       ?= dist

# the agent must exist for every GitHub-hosted runner OS/arch
AGENT_PLATFORMS  ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
# server runs on the box; cli runs wherever the operator is
SERVER_PLATFORMS ?= linux/amd64 linux/arm64
CLI_PLATFORMS    ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: all proto build build-agent build-server build-cli build-orch build-orchd clean
all: build

# regenerate the protobuf Go code (build does NOT need protoc: gen/ is committed)
proto:
	protoc --go_out=. --go_opt=module=github.com/easydev-org/ghactrl protocol/ghactrl.proto

build: build-server build-agent build-cli build-orch build-orchd

build-agent:
	@mkdir -p $(OUT)
	@for p in $(AGENT_PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; ext=; [ "$$os" = windows ] && ext=.exe; \
	  echo "  ghactrl-agent-$$os-$$arch$$ext"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS) \
	    -o $(OUT)/ghactrl-agent-$$os-$$arch$$ext ./cmd/agent || exit 1; \
	done

build-server:
	@mkdir -p $(OUT)
	@for p in $(SERVER_PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  echo "  ghactrl-server-$$os-$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS) \
	    -o $(OUT)/ghactrl-server-$$os-$$arch ./cmd/server || exit 1; \
	done
	@cp $(OUT)/ghactrl-server-linux-amd64 $(OUT)/ghactrl-server 2>/dev/null || true

build-cli:
	@mkdir -p $(OUT)
	@for p in $(CLI_PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; ext=; [ "$$os" = windows ] && ext=.exe; \
	  echo "  ghactrl-cli-$$os-$$arch$$ext"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS) \
	    -o $(OUT)/ghactrl-cli-$$os-$$arch$$ext ./cmd/cli || exit 1; \
	done

build-orch:
	@mkdir -p $(OUT)
	@for p in $(SERVER_PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  echo "  ghactrl-orch-$$os-$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS) \
	    -o $(OUT)/ghactrl-orch-$$os-$$arch ./cmd/orch || exit 1; \
	done

# orchd is the LONG-LIVED orchestration daemon (control API) that orchestrate.yml downloads as a
# prebuilt binary instead of compiling ghactrl from source on every CI run.
build-orchd:
	@mkdir -p $(OUT)
	@for p in $(SERVER_PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  echo "  ghactrl-orchd-$$os-$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS) \
	    -o $(OUT)/ghactrl-orchd-$$os-$$arch ./cmd/orchd || exit 1; \
	done

clean:
	rm -rf $(OUT)
