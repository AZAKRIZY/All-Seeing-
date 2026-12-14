VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
BUILD   := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"

.PHONY: test vet build-linux dist clean

test:
	go test -race ./...

vet:
	go vet ./...
	GOOS=linux go vet ./...

# Static Linux binaries for the VPS.
build-linux:
	GOOS=linux GOARCH=amd64 $(BUILD) -o dist/allseeing-linux-amd64 ./cmd/allseeing
	GOOS=linux GOARCH=arm64 $(BUILD) -o dist/allseeing-linux-arm64 ./cmd/allseeing

# A folder to copy to the VPS: binary + deploy files. ARCH=amd64 or arm64.
ARCH ?= amd64
dist: build-linux
	rm -rf dist/allseeing-$(ARCH)
	mkdir -p dist/allseeing-$(ARCH)
	cp dist/allseeing-linux-$(ARCH) dist/allseeing-$(ARCH)/allseeing
	cp deploy/* dist/allseeing-$(ARCH)/
	cd dist && shasum -a 256 allseeing-$(ARCH)/allseeing > allseeing-$(ARCH).sha256

clean:
	rm -rf dist
