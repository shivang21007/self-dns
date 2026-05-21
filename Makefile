BINARY := self-dns
DATA := records.json
PORT := 10535
LISTEN := 0.0.0.0:$(PORT)
CACHE := true
CACHE_TTL := 300
LDFLAGS := -X main.defaultDataPath=$(DATA) -X main.defaultCacheEnabled=$(CACHE) -X main.defaultCacheTTLSeconds=$(CACHE_TTL)
export GOCACHE := $(CURDIR)/.cache/go-build

.PHONY: help run test build fmt clean query-a query-cname query-txt

help:
	@echo "Targets:"
	@echo "  make run        Run the DNS server on $(LISTEN) with $(DATA)"
	@echo "  make test       Run tests"
	@echo "  make build      Build ./$(BINARY)"
	@echo "  make fmt        Format Go files"
	@echo "  make clean      Remove built binary"
	@echo "  make query-a    Query example.local A"
	@echo "  make query-cname Query www.example.local A"
	@echo "  make query-txt  Query example.local TXT"

run:
	go run -ldflags "$(LDFLAGS)" . -f $(DATA) -listen $(LISTEN) -cache=$(CACHE)

test:
	go test ./...

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) .

fmt:
	gofmt -w *.go

clean:
	rm -rf $(BINARY) .cache

query-a:
	dig @127.0.0.1 -p $(PORT) example.local A +short

query-cname:
	dig @127.0.0.1 -p $(PORT) www.example.local A +short

query-txt:
	dig @127.0.0.1 -p $(PORT) example.local TXT +short
