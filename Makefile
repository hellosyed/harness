.PHONY: test fuzz lint

FUZZTIME ?= 30s

test:
	go vet ./...
	go test -race ./...

fuzz:
	go test ./sse -run=^$$ -fuzz=FuzzSSEChunking -fuzztime=$(FUZZTIME)

lint:
	golangci-lint run ./...
