# self-dns

A small DNS server written in Go. It loads DNS records from a JSON file and
serves them over UDP.

## Run

```sh
go run . -f records.json -listen 0.0.0.0:53
```

Or with `make`:

```sh
make run
```

`make run` uses these Makefile variables:

```make
DATA := records.json
PORT := 10535
LISTEN := 0.0.0.0:$(PORT)
CACHE := true
CACHE_TTL := 300
```

If you run the binary directly without `-f`, it defaults to `records.json`:

```sh
./self-dns
```

When you build with `make build`, the binary default is set from the Makefile's
`DATA` value.

To use another JSON file at runtime:

```sh
./self-dns -f data.json
```

To override cache behavior at runtime:

```sh
./self-dns -f data.json --cache=false
./self-dns -f data.json --cache=true
```

`CACHE_TTL` is intentionally a build-time Makefile setting. `make build`
embeds it into the binary.

Query it with:

```sh
dig @127.0.0.1 -p 10535 example.local A
dig @127.0.0.1 -p 10535 www.example.local A
dig @127.0.0.1 -p 10535 example.local TXT
```

Port `53` usually requires elevated privileges, so use `sudo make run` when
binding to `0.0.0.0:53`. For local testing without sudo, change `PORT` in the
Makefile to something like `10535`.

## JSON Format

```json
{
  "ttl": 300,
  "upstream": "8.8.8.8:53",
  "records": [
    {"name": "example.local", "type": "A", "value": "127.0.0.1", "ttl": 60},
    {"name": "multi.example.local", "type": "A", "value": "127.0.0.1,127.0.0.2"},
    {"name": "www.example.local", "type": "CNAME", "value": "example.local"},
    {"name": "example.local", "type": "MX", "value": "10 mail.example.local"},
    {"name": "example.local", "type": "TXT", "value": "hello"}
  ]
}
```

Supported record types: `A`, `AAAA`, `CNAME`, `MX`, `NS`, and `TXT`.

The JSON file does not control the server listen port. The listen address comes
from `-listen`, and `make run` passes that flag from the Makefile.

For `A` and `AAAA` records, `value` can contain one address or comma-separated
addresses.

## Logging And Cache

Each DNS response is logged with the client address, query, resolver, response
code, answer count, and answer values:

```text
response client=127.0.0.1:52022 q=chetananeja.com. type=A class=1 resolver=local rcode=NOERROR anscount=1 ans="143.110.253.21" bytes=64 reason="matched zone record"
```

When an upstream response is cached, an additional cache line is written:

```text
cache q=shivanggupta.in. type=A store ttl=5m0s expires=2026-05-21T12:30:00+05:30 ans="104.21.7.97,172.67.130.23"
```

If `upstream` is configured, unknown names are forwarded to that upstream DNS
server. If it is empty, unknown names return `NXDOMAIN`.

## Make Targets

```sh
make test
make build
make clean
```
