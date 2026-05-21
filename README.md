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
PORT := 53
LISTEN := 0.0.0.0:$(PORT)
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
    {"name": "www.example.local", "type": "CNAME", "value": "example.local"},
    {"name": "example.local", "type": "MX", "value": "10 mail.example.local"},
    {"name": "example.local", "type": "TXT", "value": "hello"}
  ]
}
```

Supported record types: `A`, `AAAA`, `CNAME`, `MX`, `NS`, and `TXT`.

The JSON file does not control the server listen port. The listen address comes
from `-listen`, and `make run` passes that flag from the Makefile.

If `upstream` is configured, unknown names are forwarded to that upstream DNS
server. If it is empty, unknown names return `NXDOMAIN`.

## Make Targets

```sh
make test
make build
make clean
```
