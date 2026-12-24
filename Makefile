SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
GOFLAGS := -trimpath -buildvcs=false
WRAPPER := internal/installer/assets/yt-dlp.exe

BUILD_VRCVH = CGO_ENABLED=0 go build $(GOFLAGS) $(if $(filter dist,$@),-ldflags "-X main.version=$${TAG#v}") -o "$(1)" ./cmd/vrcvh
IMAGE_BUILD := nix build --no-link --print-out-paths --impure --file packaging/image.nix

.PHONY: wrapper build windows check dist image image-archive appimage

wrapper:
	mkdir -p $(dir $(WRAPPER))
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o $(WRAPPER) ./cmd/wrapper

build: wrapper
	$(call BUILD_VRCVH,bin/vrcvh)

windows: wrapper
	GOOS=windows GOARCH=amd64 $(call BUILD_VRCVH,bin/vrcvh.exe)

check: wrapper
	go mod tidy -diff
	go mod download
	go mod verify
	go vet ./...
	go test ./...
	actionlint
	bash packaging/test-release-tag.sh

dist: wrapper
	@bash packaging/release-tag.sh "$${TAG-}" >/dev/null; \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	mkdir "$$tmp/dist"; \
	archives=(); \
	for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do \
		os=$${target%/*}; arch=$${target#*/}; \
		exe=vrcvh; if [[ $$os == windows ]]; then exe=vrcvh.exe; fi; \
		GOOS=$$os GOARCH=$$arch $(call BUILD_VRCVH,$$tmp/$$exe); \
		info=$$(go version -m "$$tmp/$$exe"); \
		grep -Fxq $$'\tbuild\tGOOS='"$$os" <<<"$$info"; \
		grep -Fxq $$'\tbuild\tGOARCH='"$$arch" <<<"$$info"; \
		if [[ $$target == linux/amd64 && $$(go env GOHOSTOS)/$$(go env GOHOSTARCH) == $$target ]]; then \
			[[ $$("$$tmp/$$exe" version) == "$${TAG#v}" ]]; \
			[[ $$("$$tmp/$$exe" --version) == "vrcvh version $${TAG#v}" ]]; \
		fi; \
		base="vrcvh_$${TAG}_$${os}_$${arch}"; \
		if [[ $$os == windows ]]; then \
			archive=$$base.zip; \
			zip -qj "$$tmp/dist/$$archive" "$$tmp/$$exe"; \
			unzip -t "$$tmp/dist/$$archive"; \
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
