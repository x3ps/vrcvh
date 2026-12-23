SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
GOFLAGS := -trimpath -buildvcs=false
WRAPPER := internal/installer/assets/yt-dlp.exe

.PHONY: wrapper build windows image

wrapper:
	mkdir -p $(dir $(WRAPPER))
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o $(WRAPPER) ./cmd/wrapper

build: wrapper
	CGO_ENABLED=0 go build $(GOFLAGS) -o bin/vrcvh ./cmd/vrcvh

windows: wrapper
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o bin/vrcvh.exe ./cmd/vrcvh

image: build
	image=$$(nix build --no-link --print-out-paths --impure --file packaging/image.nix); docker load < "$$image"

.PHONY: docs docs-serve
DOCS_BASE_URL ?= https://x3ps.dev/vrcvh/

docs-serve: DOCS_BASE_URL := http://localhost:1414/
docs-serve: PAGEFIND_FLAGS := --serve
docs docs-serve:
	hugo --source docs --baseURL "$(DOCS_BASE_URL)" --minify --cleanDestinationDir --printI18nWarnings --printPathWarnings --panicOnWarning
	pagefind --site docs/public $(PAGEFIND_FLAGS)
