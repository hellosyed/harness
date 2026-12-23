.PHONY: test fuzz lint live

FUZZTIME ?= 30s

test:
	go vet ./...
	go vet -tags live ./provider/conformance
	go test -race ./...

fuzz:
	go test ./sse -run=^$$ -fuzz=FuzzSSEChunking -fuzztime=$(FUZZTIME)

# Calls real models, see README.md.
live:
	go test -tags live ./provider/conformance -run TestLive -count=1 -v

lint:
	golangci-lint run ./...
