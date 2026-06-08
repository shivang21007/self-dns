BIN_DIR:=./bin
BINARY := self-dns
DATA := records.json
PORT := 53
LISTEN := 0.0.0.0:$(PORT)
CACHE := true
CACHE_TTL := 300
LOG_FILE := $(BINARY).logs
RUN_ARGS := -f $(DATA) -listen $(LISTEN) -cache=$(CACHE)
LDFLAGS := -X main.defaultDataPath=$(DATA) -X main.defaultListenPort=$(PORT) -X main.defaultCacheEnabled=$(CACHE) -X main.defaultCacheTTLSeconds=$(CACHE_TTL)
export GOCACHE := $(CURDIR)/.cache/go-build

.PHONY: help run start logs test build fmt clean query-a query-cname query-txt

help:
	@echo "Targets:"
	@echo "  make run        Run the DNS server in foreground on $(LISTEN)"
	@echo "  make start      Build and run in background; append logs to $(LOG_FILE)"
	@echo "  make logs       Follow live logs (tail -f $(LOG_FILE))"
	@echo "  make test       Run tests"
	@echo "  make build      Build ./$(BINARY)"
	@echo "  make fmt        Format Go files"
	@echo "  make clean      Remove built binary"
	@echo "  make query-a    Query example.local A"
	@echo "  make query-cname Query www.example.local A"
	@echo "  make query-txt  Query example.local TXT"

run:
	go run -ldflags "$(LDFLAGS)" . $(RUN_ARGS)

start: build
	./$(BIN_DIR)/$(BINARY) $(RUN_ARGS) 2>&1 | tee -a $(LOG_FILE)

logs:
	tail -f $(LOG_FILE)

test:
	go test ./...

build:
	mkdir -p $(BIN_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY) .

fmt:
	gofmt -w *.go

clean:
	rm -rf $(BIN_DIR)/$(BINARY) .cache

query-a:
	dig @127.0.0.1 -p $(PORT) example.local A +short

query-cname:
	dig @127.0.0.1 -p $(PORT) www.example.local A +short

query-txt:
	dig @127.0.0.1 -p $(PORT) example.local TXT +short
