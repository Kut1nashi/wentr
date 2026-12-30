VERSION ?= 0.1.1
LDFLAGS := -s -w -X github.com/Kut1nashi/wentr/internal/cli.Version=$(VERSION)

.PHONY: build test vet clean

build:
	CGO_ENABLED=0 GOOS=windows go build -trimpath -ldflags="$(LDFLAGS)" -o dist/wentr.exe ./cmd/wentr

vet:
	go vet ./...

test:
	go test -v -count=1 ./...

clean:
	rm -rf dist
