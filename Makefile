.PHONY: build test e2e install clean fmt vet promote

BIN_DIR := $(HOME)/bin
BIN     := styx

build:
	go build -o ./bin/$(BIN) ./cmd/styx

test:
	go test ./...

e2e: build
	go test -tags e2e ./e2e/ -v -count=1

vet:
	go vet ./...

fmt:
	gofmt -w .

install: build
	@if [ -f $(BIN_DIR)/$(BIN) ] && [ ! -L $(BIN_DIR)/$(BIN) ]; then \
		mv $(BIN_DIR)/$(BIN) $(BIN_DIR)/$(BIN).old.bak; \
		echo "Backed up existing $(BIN) to $(BIN_DIR)/$(BIN).old.bak"; \
	fi
	mkdir -p $(BIN_DIR)
	cp ./bin/$(BIN) $(BIN_DIR)/$(BIN)
	@echo "Installed to $(BIN_DIR)/$(BIN)"

clean:
	rm -rf ./bin

# Release everything on staging: fast-forward main to origin/staging. The push
# to main is what starts the release workflow, so this refuses unless staging
# already contains main and its ci run passed.
promote:
	git fetch origin main staging
	@if [ "$$(git rev-parse origin/main)" = "$$(git rev-parse origin/staging)" ]; then \
		echo "promote: staging has nothing main lacks"; exit 1; \
	fi
	@if ! git merge-base --is-ancestor origin/main origin/staging; then \
		echo "promote: origin/staging does not contain origin/main; merge main into staging first"; exit 1; \
	fi
	@sha=$$(git rev-parse origin/staging); \
	result=$$(gh run list --workflow ci.yml --branch staging --commit $$sha --json conclusion --jq '.[0].conclusion') || exit 1; \
	if [ "$$result" != "success" ]; then \
		echo "promote: ci on staging $$sha is '$$result', not success"; exit 1; \
	fi
	@echo "Releasing these commits:"
	@git log --oneline origin/main..origin/staging
	git push origin origin/staging:refs/heads/main
