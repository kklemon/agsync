VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.2.0-dev")
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build build-client build-server install test vet fmt clean docker-build

all: build

build: build-client build-server

build-client:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/agsync ./cmd/agsync

build-server:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/agsync-server ./cmd/agsync-server

install:
	CGO_ENABLED=0 go install -trimpath -ldflags="$(LDFLAGS)" ./cmd/agsync
	CGO_ENABLED=0 go install -trimpath -ldflags="$(LDFLAGS)" ./cmd/agsync-server

test:
	go test -race -v ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./internal

docker-build:
	docker build --build-arg VERSION=$(VERSION) -t agsync-server:latest .

clean:
	rm -rf bin dist
