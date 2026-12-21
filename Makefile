.PHONY: all vet test build cross clean

PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

all: test build

vet:
	go vet ./...

test: vet
	go test -race -v ./...

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o bin/ftpfastsrv ./cmd/ftpfastsrv
	CGO_ENABLED=0 go build -trimpath -o bin/ftpfast ./cmd/ftpfast

cross:
	mkdir -p dist
	@for platform in $(PLATFORMS); do \
		os=$${platform%/*}; \
		arch=$${platform#*/}; \
		ext=""; if [ "$$os" = windows ]; then ext=.exe; fi; \
		echo "Building $$os/$$arch..."; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -o dist/ftpfastsrv-$$os-$$arch$$ext ./cmd/ftpfastsrv || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -o dist/ftpfast-$$os-$$arch$$ext ./cmd/ftpfast || exit 1; \
	done

clean:
	rm -rf bin dist
