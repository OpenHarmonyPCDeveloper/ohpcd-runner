# 常用入口。除 Go 之外没有别的依赖。
VERSION ?= 0.0.4
export VERSION

.PHONY: build test vet fmt check clean

build:
	scripts/build.sh linux-amd64

test:
	go test ./...

vet:
	go vet ./...

fmt:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then echo "gofmt needs to be run on:"; echo "$$out"; exit 1; fi

check: fmt vet
	go build ./...
	go test ./...

clean:
	rm -rf dist
