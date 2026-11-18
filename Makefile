BINARY := bin/bot

.PHONY: build run check fmt test clean

build:
	go build -o $(BINARY) ./cmd/bot

run:
	go run ./cmd/bot

check: fmt
	go vet ./cmd/... ./internal/...
	go test -race ./cmd/... ./internal/...

test:
	go test -race ./cmd/... ./internal/...

fmt:
	@unformatted=$$(gofmt -l ./cmd ./internal); \
	if [ -n "$$unformatted" ]; then echo "gofmt нужен: $$unformatted"; exit 1; fi

clean:
	rm -rf bin
