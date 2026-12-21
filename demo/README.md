# ftpfast demo

A self-contained local setup: a server (`ftpfastsrv`) and client (`ftpfast`) with two test accounts.

| Item | Account 1 | Account 2 |
|------|-----------|-----------|
| Username | `test` | `test2` |
| Password | `password` | `password2` |
| Server storage | `data/demo/test/` | `data/demo/test2/` |

Each user is jailed to its own directory, so neither can see the other's files.

| Item | Value |
|------|-------|
| Address | `127.0.0.1:2121` (explicit FTPS, self-signed cert) |
| Server config | [ftpfastsrv.yaml](ftpfastsrv.yaml) |
| TLS cert/key | `tls/server.crt`, `tls/server.key` (self-signed, for `localhost`/`127.0.0.1`) |

All paths in the server config and in the commands below are relative, so run every command below **from this `demo/` directory**.
The demo credentials and key are for local testing only. Never use them in production.

## 1. Build

```sh
make -C .. build        # creates ../bin/ftpfast and ../bin/ftpfastsrv
```

## 2. Start the server

In one terminal:

```sh
../bin/ftpfastsrv --config ftpfastsrv.yaml
```

Check it is up: `curl http://127.0.0.1:9121/healthz`

The client needs no config file. Everything is a command-line option, and the defaults already
point at this server (`127.0.0.1`, port `2121`, explicit FTPS). In a second terminal, still in
`demo/`, define a shortcut (an alias works in both zsh and bash):

```sh
alias ff='../bin/ftpfast --user test --password password --insecure --state-dir client-state'
alias ff2='../bin/ftpfast --user test2 --password password2 --insecure --state-dir client-state'
```

`--insecure` accepts the demo's self-signed certificate. `--state-dir` keeps resume data in
`demo/client-state` (the default is a per-user temp directory).

## 3. Interactive session (like `ftp` on macOS)

To see the effective settings (the password is not shown), run `ff --show-config`.

Running `ftpfast` with no subcommand opens an `ftp`-style prompt. You can also pass a host and
port, as with `ftp host port`. Plain FTP commands run as normal FTP; `get`/`put`/`mget`/`mput`
automatically use parallel multipart transfers when the server supports them (and fall back to
ordinary single-stream FTP when it doesn't).

```sh
head -c 230000000 /dev/urandom > sample.bin     # ~23 MB sample file

ff shell
```

```text
Connected to 127.0.0.1.
230 User test logged in.
ftpfast> mkdir uploads
ftpfast> cd uploads
ftpfast> put sample.bin
local: sample.bin remote: sample.bin
23000000 bytes sent in 0.4 secs (...) [multipart, 5 parts]
ftpfast> ls
ftpfast> rename sample.bin renamed.bin
ftpfast> get renamed.bin downloaded.bin
ftpfast> quit
```

Supported commands: `ls`/`dir`, `nlist`, `pwd`, `cd`, `cdup`, `lcd`, `get`/`recv`, `put`/`send`,
`mget`, `mput`, `mdelete`, `delete`, `mkdir`, `rmdir`, `rename`, `size`, `binary`, `type`, `prompt`,
`status`, `help`/`?`, `!cmd` (local shell), `quit`/`bye`/`exit`. ftpfast extras: `multipart on|off`
(parallel multipart vs plain single-stream FTP; also `--no-multipart` on the command line),
`mpstatus`,
`resume`, `abort`. Press Ctrl-C during a transfer to interrupt it without leaving the shell.
`mget`/`mput`/`mdelete` ask `y/n` for each file; type `prompt` to turn that off. Transfers are
always binary (`type I`).

### Second account

```sh
ff2 shell     # test2 / password2
```

Log in as `test2` and run `ls`: you will not see `test`'s `uploads` directory.

## 4. One-shot commands

The non-interactive subcommands still work, for scripts:

```sh
ff mkdir -p /uploads
ff put sample.bin /uploads/sample.bin     # parallel multipart upload
ff ls /uploads
mkdir -p downloads
ff get /uploads/sample.bin downloads/sample.bin
cmp sample.bin downloads/sample.bin && echo "identical"
```

The uploaded file is stored on the server at `data/demo/test/uploads/sample.bin`.

```sh
ff status /uploads/sample.bin   # server-side part status and local manifests
ff resume                       # resume an interrupted transfer
ff abort /uploads/sample.bin    # abort an in-progress upload
ff rm /uploads/sample.bin
```

## cp / mv / ls / rm with ftp:// URLs

Credentials can be given in the URL, so no config is needed (use `--insecure` for the demo's
self-signed cert):

```sh
U=ftp://test:password@69.16.215.76:2121
../bin/ftpfast --insecure cp sample.bin $U/uploads/sample.bin    # upload
../bin/ftpfast --insecure ls $U/uploads
../bin/ftpfast --insecure mv $U/uploads/sample.bin $U/uploads/renamed.bin   # server-side rename
../bin/ftpfast --insecure cp $U/uploads/renamed.bin ./back.bin   # download
../bin/ftpfast --insecure rm $U/uploads/renamed.bin
```

Plain paths in `cp`/`mv` are local. Special characters in a URL password must be
percent-encoded, and a trailing `/` on the destination keeps the source file name.
See the main README for the full list.

## Upload a file in one command, with a progress bar

```sh
head -c 20971520 /dev/urandom > sample.bin    # 20 MiB test file

# with cp and a URL (credentials in the URL, no config file needed)
../bin/ftpfast --insecure cp sample.bin ftp://test:password@127.0.0.1:2121/uploads/sample.bin

# or with the ff alias and put
ff put sample.bin /uploads/sample.bin

# with cp and a URL using without multipart upload (credentials in the URL, no config file needed)
../bin/ftpfast --insecure --no-xmp cp sample.bin ftp://test:password@127.0.0.1:2121/uploads/sample.bin

```

The /uploads directory must exist first (`ff mkdir -p /uploads`).

The bar is drawn on stderr and shows percent, bytes, rate, elapsed time and ETA. When the
transfer finishes it is replaced by the actual total time:

```
[##############################] 100.0% 20.0MiB in 2.8s (7.2MiB/s)
uploaded /tmp/s20.bin -> /bench/multi.bin (20971520 bytes, 4 parts, multipart)
```

Use `--no-progress` to turn the bar off (for scripts). `get` shows the same bar.

## Compare plain FTP vs multipart

`--no-multipart` makes `ftpfast` use a single ordinary FTP stream; the default uses parallel
parts. On localhost both are limited only by disk/CPU, so the demo account `test2` is throttled
to 2 MiB/s **per data connection** (`max_upload_bps` in [ftpfastsrv.yaml](ftpfastsrv.yaml)). This
mimics a WAN where a single TCP stream cannot fill the link.

```sh
head -c 20971520 /dev/urandom > big.bin        # 20 MiB test file
ff2 mkdir -p /bench

ff2 --no-multipart put big.bin /bench/plain.bin   # standard FTP, 1 stream
ff2 put big.bin /bench/multi.bin                  # multipart, 4 parallel streams
```

Sample result:

| Mode | Streams | Time | Throughput |
|------|---------|------|------------|
| Plain FTP (`--no-multipart`) | 1 | 10.1s | 2.0 MiB/s |
| Multipart (default) | 4 | 2.8s | 7.2 MiB/s |

Add `--upload-concurrency N` for more parallelism. Downloads
compare the same way with `get`. Restart the server after editing `ftpfastsrv.yaml`.

Any ordinary FTP client works too (explicit FTPS and a self-signed cert are required, since
`allow_plaintext_auth` is `false`). For example with `curl`:

```sh
curl --ssl-reqd -k -u test:password -T sample.bin ftp://127.0.0.1:2121/uploads/sample2.bin
```

## Changing a password

```sh
printf '%s' 'new-password' | ../bin/ftpfastsrv --hash-password
```

Paste the output into the user's `password_hash` in `ftpfastsrv.yaml`, update the password
in the `ff`/`ff2` aliases and `ftp://user:password@host/path` URLs, then reload the server with `kill -HUP <ftpfastsrv pid>`.

## Reset

Stop the server (Ctrl-C), then:

```sh
rm -rf data/* manifests/* client-state/* downloads sample.bin
```