# ftpfast SDK examples

One example per SDK. Each connects to an ftpfast server, uploads a **500 MB** file twice — first as a plain
single-stream FTP upload, then with ftpfast's multipart delivery — and prints both times and the difference.

| Language | Folder | Run |
|----------|--------|-----|
| Go | [`golang/`](golang) | `cd golang && go run .` |
| Node.js (TypeScript) | [`nodejs/`](nodejs) | `cd nodejs && npm install && npm start` |
| .NET (C#) | [`dotnet/`](dotnet) | `cd dotnet && dotnet run -c Release` |

By default they use the test server `127.0.0.1`, port `2121`, user `test`, password `password`, explicit FTPS.
That server uses a self-signed certificate, so the examples skip certificate verification unless you set
`FTPFAST_INSECURE=0`. The test file is generated in your temp directory (500 MB of random data) and both remote
files are deleted at the end.

Sample output:

```text
ftpfast upload comparison (Go SDK)
server : 127.0.0.1:2121 (user test, TLS true)
file   : 500 MB of random data
server supports multipart (X-MP): true

[1/2] single-stream upload (plain STOR, one connection)
      done in 96.4 s  (5.19 MB/s)

[2/2] multipart upload (16 MiB parts, up to 16 parallel connections)
      done in 21.7 s  (23.04 MB/s), mode=multipart, 30 parts
---------------------------------------------------------------
single-stream :     96.4 s      5.19 MB/s
multipart     :     21.7 s     23.04 MB/s
multipart was 4.44x faster: saved 74.7 s (77% less time)
```

(The numbers above are illustrative; your result depends on the link between you and the server.)

## Settings

All optional environment variables:

| Variable | Default | Meaning |
|----------|---------|---------|
| `FTPFAST_HOST` / `FTPFAST_PORT` | `127.0.0.1` / `2121` | server |
| `FTPFAST_USER` / `FTPFAST_PASSWORD` | `test` / `password` | credentials |
| `FTPFAST_INSECURE` | `1` | `0` verifies the TLS certificate |
| `FTPFAST_NO_TLS` | `0` | `1` uses plain FTP |
| `FTPFAST_REMOTE_DIR` | `/uploads` | remote folder the test files are uploaded to (and deleted from) |
| `FTPFAST_FILE_MB` | `500` | size of the test file in MB |
| `FTPFAST_PART_MIB` | `16` | multipart part size |
| `FTPFAST_CONCURRENCY` | `16` | parallel part uploads |

## Network requirements

Passive-mode FTP needs the server's control port **and** its passive data port range to be reachable from your
machine (`passive.port_min`–`port_max` in the server config, 50000–50499 by default). If the control connection
works but the transfer fails with a data-connection timeout, the server's firewall is blocking that range.

## What to expect

Multipart pays off on links with latency or per-connection throttling, where one TCP stream cannot fill the pipe.
Over a loopback connection (`FTPFAST_HOST=127.0.0.1`) a single stream is already CPU-bound, so multipart can be
slightly *slower* there because every part is SHA-256 hashed and sent on its own TLS connection.
