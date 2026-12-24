SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
GOFLAGS := -trimpath -buildvcs=false
WRAPPER := internal/installer/assets/yt-dlp.exe
TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64
export GOTOOLCHAIN := local

BUILD_VRCVH = CGO_ENABLED=0 go build $(GOFLAGS) $(if $(filter dist,$@),-ldflags "-X main.version=$${TAG#v}") -o "$(1)" ./cmd/vrcvh
IMAGE_BUILD := nix build --no-link --print-out-paths --impure --file packaging/image.nix

.PHONY: wrapper build windows check test lint race scan dist image image-archive appimage

define CHECK_BINARY
info=$$(go version -m "$(1)"); \
[[ $${info%%$$'\n'*} == "$(1): go$$(awk '/^go / {print $$2}' go.mod)" ]]; \
grep -Fxq $$'\tbuild\tGOOS='"$(2)" <<<"$$info"; \
grep -Fxq $$'\tbuild\tGOARCH='"$(3)" <<<"$$info"; \
grep -Fxq $$'\tbuild\tCGO_ENABLED=0' <<<"$$info"
endef

wrapper:
	mkdir -p $(dir $(WRAPPER))
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o $(WRAPPER) ./cmd/wrapper
	@$(call CHECK_BINARY,$(WRAPPER),windows,amd64)

build: wrapper
	$(call BUILD_VRCVH,bin/vrcvh)

windows: wrapper
	GOOS=windows GOARCH=amd64 $(call BUILD_VRCVH,bin/vrcvh.exe)

check: test lint

test: wrapper
	go mod tidy -diff
	go mod download
	go mod verify
	go vet ./...
	go test ./...

race: wrapper
	go test -race ./internal/{server,cache,bandwidth,manifest,resolver,virtualmp4}

scan: wrapper
	@status=0; for target in $(TARGETS); do \
		echo "Scanning $$target"; \
		GOOS=$${target%/*} GOARCH=$${target#*/} CGO_ENABLED=0 govulncheck ./... || status=$$?; \
	done; exit $$status

lint:
	actionlint .github/workflows/*.yml
	bash packaging/test-release-tag.sh

dist: wrapper
	@bash packaging/release-tag.sh "$${TAG-}" >/dev/null; \
	targets=($(TARGETS)); \
	if [[ -n $${DIST_TARGET-} ]]; then \
		valid=false; for target in "$${targets[@]}"; do \
			if [[ $$target == "$$DIST_TARGET" ]]; then valid=true; fi; \
		done; \
		$$valid || { echo "Unknown DIST_TARGET: $$DIST_TARGET" >&2; exit 1; }; \
		targets=("$$DIST_TARGET"); \
	fi; \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	mkdir "$$tmp/dist"; \
	archives=(); \
	host=$$(go env GOHOSTOS)/$$(go env GOHOSTARCH); \
	for target in "$${targets[@]}"; do \
		os=$${target%/*}; arch=$${target#*/}; \
		exe=vrcvh; if [[ $$os == windows ]]; then exe=vrcvh.exe; fi; \
		GOOS=$$os GOARCH=$$arch $(call BUILD_VRCVH,$$tmp/$$exe); \
		$(call CHECK_BINARY,$$tmp/$$exe,$$os,$$arch); \
		if [[ $$host == "$$target" ]]; then \
			[[ $$("$$tmp/$$exe" version) == "$${TAG#v}" ]]; \
			[[ $$("$$tmp/$$exe" --version) == "vrcvh version $${TAG#v}" ]]; \
		fi; \
		base="vrcvh_$${TAG}_$${os}_$${arch}"; \
		if [[ $$os == windows ]]; then \
			archive=$$base.zip; \
			zip -qj "$$tmp/dist/$$archive" "$$tmp/$$exe"; \
			unzip -t "$$tmp/dist/$$archive"; \
			[[ $$(unzip -Z1 "$$tmp/dist/$$archive") == "$$exe" ]]; \
		else \
			archive=$$base.tar.gz; \
			tar -czf "$$tmp/dist/$$archive" -C "$$tmp" "$$exe"; \
			[[ $$(tar -tzf "$$tmp/dist/$$archive") == "$$exe" ]]; \
		fi; \
		archives+=("$$archive"); \
	done; \
	(cd "$$tmp/dist"; printf '%s\n' "$${archives[@]}" | LC_ALL=C sort | xargs sha256sum > SHA256SUMS; \
		sha256sum -c SHA256SUMS); \
	mkdir -p bin; rm -rf bin/dist; mv "$$tmp/dist" bin/dist

image: build
	image=$$($(IMAGE_BUILD)); docker load < "$$image"

image-archive:
	@test -f bin/vrcvh && test -x bin/vrcvh || { echo 'expected executable bin/vrcvh' >&2; exit 1; }
	@$(IMAGE_BUILD)

appimage:
	@bash packaging/appimage.sh

.PHONY: docs docs-serve
DOCS_BASE_URL ?= https://x3ps.dev/vrcvh/

docs-serve: DOCS_BASE_URL := http://localhost:1414/
docs-serve: PAGEFIND_FLAGS := --serve
docs docs-serve:
	hugo --source docs --baseURL "$(DOCS_BASE_URL)" --minify --cleanDestinationDir --printI18nWarnings --printPathWarnings --panicOnWarning
	pagefind --site docs/public $(PAGEFIND_FLAGS)
