.PHONY: build test vet clean

BIN := bin/clerk

build:
	@mkdir -p bin
	GOPROXY=off CGO_ENABLED=0 go build -trimpath -o $(BIN) ./cmd/clerk

test:
	GOPROXY=off go vet ./...
	GOPROXY=off go test -v -race -count=1 ./...

vet:
	GOPROXY=off go vet ./...

clean:
	rm -rf bin/
