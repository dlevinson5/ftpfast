import * as net from 'net';
import * as tls from 'tls';
import { pipeline } from 'stream/promises';
import { Readable, Transform } from 'stream';
import { ResolvedConfig } from './config';
import {
  AbortedError,
  AuthenticationError,
  FTPFastError,
  NoUploadError,
  TlsError,
  replyError,
} from './errors';
import { MultipartStatus } from './types';

/** A complete FTP reply. @internal */
export interface Reply {
  code: number;
  /** Full reply text; multi-line replies keep every line, joined with `\n`. */
  message: string;
}

/** Splits the control stream into replies (single and multi-line). */
class ReplyReader {
  private buf = '';
  private lines: string[] = [];
  private terminator = '';
  private queue: Reply[] = [];
  private waiter?: { resolve: (r: Reply) => void; reject: (e: Error) => void; timer?: NodeJS.Timeout };
  private error?: Error;

  push(chunk: string): void {
    this.buf += chunk;
    let idx: number;
    while ((idx = this.buf.indexOf('\n')) >= 0) {
      const line = this.buf.slice(0, idx).replace(/\r$/, '');
      this.buf = this.buf.slice(idx + 1);
      this.onLine(line);
    }
  }

  private onLine(line: string): void {
    this.lines.push(line);
    if (line.length < 3) return;
    if (this.terminator === '') {
      if (line.length >= 4 && line[3] === '-') {
        this.terminator = line.slice(0, 3) + ' ';
        return;
      }
      const code = Number(line.slice(0, 3));
      if (!Number.isInteger(code)) {
        this.fail(new FTPFastError(`malformed reply "${line}"`));
        return;
      }
      this.complete(code);
      return;
    }
    if (line.startsWith(this.terminator)) this.complete(Number(line.slice(0, 3)));
  }

  private complete(code: number): void {
    const reply: Reply = { code, message: this.lines.join('\n') };
    this.lines = [];
    this.terminator = '';
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = undefined;
      if (w.timer) clearTimeout(w.timer);
      w.resolve(reply);
    } else {
      this.queue.push(reply);
    }
  }

  fail(err: Error): void {
    if (this.error) return;
    this.error = err;
    if (this.waiter) {
      const w = this.waiter;
      this.waiter = undefined;
      if (w.timer) clearTimeout(w.timer);
      w.reject(err);
    }
  }

  read(timeoutMs: number, onTimeout: () => void): Promise<Reply> {
    const queued = this.queue.shift();
    if (queued) return Promise.resolve(queued);
    if (this.error) return Promise.reject(this.error);
    return new Promise<Reply>((resolve, reject) => {
      const waiter: NonNullable<ReplyReader['waiter']> = { resolve, reject };
      if (timeoutMs > 0) {
        waiter.timer = setTimeout(() => {
          this.waiter = undefined;
          onTimeout();
          reject(new FTPFastError(`timed out after ${timeoutMs} ms waiting for the server reply`));
        }, timeoutMs);
      }
      this.waiter = waiter;
    });
  }
}

function waitFor(sock: net.Socket, event: 'connect' | 'secureConnect', timeoutMs: number, what: string): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      cleanup();
      sock.destroy();
      reject(new FTPFastError(`${what} timed out after ${timeoutMs} ms`));
    }, timeoutMs);
    const onOk = (): void => {
      cleanup();
      resolve();
    };
    const onErr = (e: Error): void => {
      cleanup();
      reject(e);
    };
    const onClose = (): void => {
      cleanup();
      reject(new FTPFastError(`${what}: connection closed`));
    };
    const cleanup = (): void => {
      clearTimeout(timer);
      sock.removeListener(event, onOk);
      sock.removeListener('error', onErr);
      sock.removeListener('close', onClose);
    };
    sock.once(event, onOk);
    sock.once('error', onErr);
    sock.once('close', onClose);
  });
}

/**
 * One authenticated FTP/FTPS control connection. The controller uses one for
 * standard commands and every transfer worker owns its own.
 * @internal
 */
export class Session {
  /** Parsed `FEAT` response (upper-cased feature name to arguments). */
  feats = new Map<string, string>();
  broken = false;

  private raw!: net.Socket;
  private ctl!: net.Socket;
  private readonly reader = new ReplyReader();
  private dataProtected = false;
  private tlsSession?: Buffer;
  private readonly dataSockets = new Set<net.Socket>();
  private readonly onAbort = (): void => this.destroy();
  private rejectDead!: (e: Error) => void;
  /** Rejects as soon as {@link destroy} is called; Node does not always settle stream operations on a destroyed socket. */
  private readonly dead = new Promise<never>((_, reject) => {
    this.rejectDead = reject;
  });

  private constructor(
    private readonly cfg: ResolvedConfig,
    private readonly signal?: AbortSignal,
  ) {
    this.dead.catch(() => undefined);
  }

  /** Settles with `p`, or rejects when the session is destroyed first. */
  private alive<T>(p: Promise<T>): Promise<T> {
    return Promise.race([p, this.dead]);
  }

  /** Connects, negotiates explicit FTPS (when enabled), logs in, selects `TYPE I` and reads `FEAT`. */
  static async open(cfg: ResolvedConfig, signal?: AbortSignal): Promise<Session> {
    if (signal?.aborted) throw new AbortedError();
    const s = new Session(cfg, signal);
    signal?.addEventListener('abort', s.onAbort, { once: true });
    try {
      await s.init();
    } catch (e) {
      s.destroy();
      if (signal?.aborted) throw new AbortedError();
      throw e;
    }
    return s;
  }

  hasXMP(): boolean {
    return this.feats.has('X-MP');
  }

  hasRestStream(): boolean {
    return (this.feats.get('REST') ?? '').toUpperCase().includes('STREAM');
  }

  private attachControl(sock: net.Socket): void {
    this.ctl = sock;
    sock.setEncoding('utf8');
    sock.on('data', (d: string) => this.reader.push(d));
    sock.on('error', (e) => {
      this.broken = true;
      this.reader.fail(e);
    });
    sock.on('close', () => {
      this.broken = true;
      this.reader.fail(new FTPFastError('connection closed by the server'));
    });
  }

  private tlsOptions(socket: net.Socket): tls.ConnectionOptions {
    const opts: tls.ConnectionOptions = {
      socket,
      minVersion: this.cfg.tlsMinVersion === '1.3' ? 'TLSv1.3' : 'TLSv1.2',
      rejectUnauthorized: !this.cfg.insecureSkipVerify,
    };
    if (net.isIP(this.cfg.host) === 0) opts.servername = this.cfg.host;
    return opts;
  }

  private async init(): Promise<void> {
    const t = this.cfg.timeoutMs;
    const raw = net.connect({ host: this.cfg.host, port: this.cfg.port });
    raw.setNoDelay(true);
    this.raw = raw;
    // Errors raised before the control handlers are attached must not crash the process.
    await waitFor(raw, 'connect', t, 'connect');
    this.attachControl(raw);

    const greeting = await this.readReply(t);
    if (greeting.code !== 220) throw replyError(greeting.code, greeting.message);

    if (this.cfg.tls) {
      const r = await this.cmd('AUTH TLS');
      if (r.code !== 234) throw new TlsError(`AUTH TLS rejected: ${r.code} ${r.message}`);
      raw.removeAllListeners('data');
      raw.removeAllListeners('error');
      raw.removeAllListeners('close');
      raw.setEncoding(null as unknown as BufferEncoding);
      let secure: tls.TLSSocket;
      try {
        secure = tls.connect(this.tlsOptions(raw));
        secure.on('session', (s: Buffer) => {
          this.tlsSession = s;
        });
        await waitFor(secure, 'secureConnect', t, 'TLS handshake');
      } catch (e) {
        throw new TlsError(`TLS handshake failed: ${(e as Error).message}`, e);
      }
      this.attachControl(secure);
      await this.expect([200], 'PBSZ 0');
      await this.expect([200], 'PROT P');
      this.dataProtected = true;
    }

    let r = await this.cmd(`USER ${this.cfg.username}`);
    if (r.code === 331) r = await this.cmd(`PASS ${this.cfg.password}`);
    if (r.code !== 230) throw new AuthenticationError(`authentication failed: ${r.code} ${r.message}`);
    await this.expect([200], 'TYPE I');
    const feat = await this.cmd('FEAT');
    if (feat.code === 211) this.feats = parseFeat(feat.message);
  }

  /** Closes every socket immediately; the session cannot be used afterwards. */
  destroy(): void {
    this.broken = true;
    this.signal?.removeEventListener('abort', this.onAbort);
    // Newest first: TLS sockets are destroyed before the sockets they wrap.
    for (const d of [...this.dataSockets].reverse()) d.destroy();
    this.dataSockets.clear();
    this.ctl?.destroy();
    this.raw?.destroy();
    const err = new FTPFastError('the connection was closed');
    this.reader.fail(err);
    this.rejectDead(err);
  }

  /** Sends `QUIT` (best effort) and closes the connection. */
  async close(): Promise<void> {
    if (!this.broken) {
      try {
        await this.cmd('QUIT', 2000);
      } catch {
        /* best effort */
      }
    }
    this.destroy();
  }

  private readReply(timeoutMs: number): Promise<Reply> {
    return this.reader.read(timeoutMs, () => {
      this.broken = true;
      this.destroy();
    });
  }

  /** Sends one command and reads its reply. `timeoutMs = 0` waits indefinitely. */
  async cmd(line: string, timeoutMs: number = this.cfg.timeoutMs): Promise<Reply> {
    if (/[\r\n]/.test(line)) throw new FTPFastError('invalid FTP command: contains CR/LF');
    if (this.broken) throw new FTPFastError('the connection is closed');
    await this.alive(
      new Promise<void>((resolve, reject) => {
        this.ctl.write(line + '\r\n', 'utf8', (err) => (err ? reject(err) : resolve()));
      }),
    );
    return this.readReply(timeoutMs);
  }

  /** Sends a command and requires one of the `want` reply codes. */
  async expect(want: number[], line: string, timeoutMs?: number): Promise<string> {
    const r = await this.cmd(line, timeoutMs);
    if (!want.includes(r.code)) throw replyError(r.code, r.message);
    return r.message;
  }

  private async openData(): Promise<net.Socket> {
    let port: number;
    const epsv = await this.cmd('EPSV');
    if (epsv.code === 229) {
      const m = /\(\|\|\|(\d+)\|\)/.exec(epsv.message);
      if (!m) throw new FTPFastError(`malformed EPSV reply "${epsv.message}"`);
      port = Number(m[1]);
    } else {
      const pasv = await this.cmd('PASV');
      if (pasv.code !== 227) throw replyError(pasv.code, pasv.message);
      const m = /\((\d+),(\d+),(\d+),(\d+),(\d+),(\d+)\)/.exec(pasv.message);
      if (!m) throw new FTPFastError(`malformed PASV reply "${pasv.message}"`);
      port = Number(m[5]) * 256 + Number(m[6]);
    }
    // Always connect to the control host (NAT-safe), ignoring any advertised PASV address.
    const sock = net.connect({ host: this.cfg.host, port });
    sock.setNoDelay(true);
    this.dataSockets.add(sock);
    sock.once('close', () => this.dataSockets.delete(sock));
    try {
      await waitFor(sock, 'connect', this.cfg.timeoutMs, 'data connection');
    } catch (e) {
      sock.destroy();
      throw e;
    }
    return sock;
  }

  /**
   * Opens a data connection, issues an optional `REST` and the transfer
   * command, and returns the (TLS wrapped when `PROT P`) data socket after the
   * `150`/`125` preliminary reply.
   */
  private async startTransfer(rest: number, command: string): Promise<net.Socket> {
    let sock = await this.openData();
    try {
      if (rest > 0) await this.expect([350], `REST ${rest}`);
      const r = await this.cmd(command);
      if (r.code !== 150 && r.code !== 125) throw replyError(r.code, r.message);
      if (this.dataProtected) {
        const opts = this.tlsOptions(sock);
        if (this.tlsSession) opts.session = this.tlsSession;
        const secure = tls.connect({ ...opts, socket: sock });
        this.dataSockets.add(secure);
        secure.once('close', () => this.dataSockets.delete(secure));
        try {
          await waitFor(secure, 'secureConnect', this.cfg.timeoutMs, 'data channel TLS handshake');
        } catch (e) {
          secure.destroy();
          throw new TlsError(`data channel TLS handshake failed: ${(e as Error).message}`, e);
        }
        sock = secure;
      }
      return sock;
    } catch (e) {
      this.broken = true;
      sock.destroy();
      throw e;
    }
  }

  private async finishTransfer(ok: number[]): Promise<void> {
    const r = await this.readReply(0);
    if (!ok.includes(r.code)) throw replyError(r.code, r.message);
  }

  /** Uploads `source` with `STOR`, starting at `rest`. `onBytes` observes progress. */
  async stor(remotePath: string, rest: number, source: Readable, onBytes?: (n: number) => void): Promise<void> {
    const dc = await this.startTransfer(rest, `STOR ${remotePath}`);
    try {
      const counter = new Transform({
        transform(chunk: Buffer, _enc, cb): void {
          onBytes?.(chunk.length);
          cb(null, chunk);
        },
      });
      // A destroyed data socket does not always make pipeline() settle, so race it against 'close'.
      const closed = new Promise<never>((_, reject) => {
        const fail = (): void => reject(new FTPFastError('data connection closed before the transfer completed'));
        if (dc.destroyed) fail();
        else dc.once('close', fail);
      });
      await this.alive(Promise.race([pipeline(source, counter, dc), closed]));
      await this.finishTransfer([226, 250]);
    } catch (e) {
      this.broken = true;
      throw e;
    } finally {
      dc.destroy();
    }
  }

  /**
   * Downloads `[offset, offset+length)` of `remotePath`, handing every chunk
   * and its offset within the range to `write`. `length < 0` reads to EOF.
   * Returns the number of bytes received.
   */
  async retr(
    remotePath: string,
    offset: number,
    length: number,
    write: (chunk: Buffer, position: number) => Promise<void>,
  ): Promise<number> {
    const dc = await this.startTransfer(offset, `RETR ${remotePath}`);
    let n = 0;
    try {
      await this.alive(
        (async (): Promise<void> => {
          for await (const raw of dc) {
            let chunk = raw as Buffer;
            if (length >= 0 && n + chunk.length > length) chunk = chunk.subarray(0, length - n);
            if (chunk.length > 0) await write(chunk, n);
            n += chunk.length;
            if (length >= 0 && n >= length) break;
          }
        })(),
      );
    } catch (e) {
      this.broken = true;
      throw e;
    } finally {
      dc.destroy();
    }
    try {
      // Closing an interior range early makes the server answer 426/451; that is expected.
      await this.finishTransfer(length >= 0 ? [226, 250, 426, 451] : [226, 250]);
    } catch (e) {
      this.broken = true;
      throw e;
    }
    if (length >= 0 && n !== length) throw new FTPFastError(`short range read: got ${n} of ${length} bytes`);
    return n;
  }

  /** Runs `LIST` or `NLST` and returns the non-empty lines. */
  async listing(verb: 'LIST' | 'NLST', path: string): Promise<string[]> {
    const dc = await this.startTransfer(0, path === '' ? verb : `${verb} ${path}`);
    const chunks: Buffer[] = [];
    try {
      await this.alive(
        (async (): Promise<void> => {
          for await (const c of dc) chunks.push(c as Buffer);
        })(),
      );
    } catch (e) {
      this.broken = true;
      throw e;
    } finally {
      dc.destroy();
    }
    await this.finishTransfer([226, 250]);
    return Buffer.concat(chunks)
      .toString('utf8')
      .replace(/\r\n/g, '\n')
      .split('\n')
      .filter((l) => l !== '');
  }

  async pwd(): Promise<string> {
    const msg = await this.expect([257], 'PWD');
    const s = msg.indexOf('"');
    const e = msg.lastIndexOf('"');
    if (s >= 0 && e > s) return msg.slice(s + 1, e);
    throw new FTPFastError(`malformed PWD reply "${msg}"`);
  }

  async size(path: string): Promise<number> {
    const msg = await this.expect([213], `SIZE ${path}`);
    const parts = msg.trim().split(/\s+/);
    const n = Number(parts[parts.length - 1]);
    if (!Number.isFinite(n)) throw new FTPFastError(`malformed SIZE reply "${msg}"`);
    return n;
  }

  async mdtm(path: string): Promise<Date> {
    const msg = await this.expect([213], `MDTM ${path}`);
    const v = msg.trim().split(/\s+/).pop() ?? '';
    const m = /^(\d{4})(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})/.exec(v);
    if (!m) throw new FTPFastError(`malformed MDTM reply "${msg}"`);
    return new Date(Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +m[6]));
  }

  async mkdirAll(path: string): Promise<void> {
    let cur = path.startsWith('/') ? '/' : '';
    let lastErr: unknown;
    for (const seg of path.split('/').filter((s) => s !== '')) {
      cur = cur === '' || cur === '/' ? cur + seg : `${cur}/${seg}`;
      try {
        await this.expect([257], `MKD ${cur}`);
        lastErr = undefined;
      } catch (e) {
        lastErr = e;
      }
    }
    if (lastErr !== undefined) {
      // The final segment may already exist; confirm with a CWD round trip.
      try {
        const wd = await this.pwd();
        await this.expect([250], `CWD ${cur}`);
        await this.expect([250], `CWD ${wd}`);
        return;
      } catch {
        throw lastErr;
      }
    }
  }

  /** `SITE MPINIT`: starts (or idempotently resumes) a server-side multipart upload. */
  async mpInit(partSize: number, totalSize: number, remotePath: string): Promise<{ uploadId: string; partSize: number }> {
    const msg = await this.expect([200], `SITE MPINIT ${partSize} ${totalSize} ${remotePath}`);
    const id = /upload_id=(\S+)/.exec(msg);
    if (!id) throw new FTPFastError(`MPINIT reply missing upload_id: "${msg}"`);
    const ps = /part_size=(\d+)/.exec(msg);
    return { uploadId: id[1], partSize: ps ? Number(ps[1]) : partSize };
  }

  /** `SITE MPPART` + `STOR`: arms part `partNum` and streams its bytes. */
  async mpPartStor(
    uploadId: string,
    partNum: number,
    size: number,
    sha256Hex: string,
    remotePath: string,
    source: Readable,
  ): Promise<void> {
    await this.expect([200], `SITE MPPART ${uploadId} ${partNum} ${size} ${sha256Hex}`);
    await this.stor(remotePath, 0, source);
  }

  /** `SITE MPCOMPLETE`: commits the upload (no reply timeout; may take a while). */
  async mpComplete(uploadId: string): Promise<void> {
    await this.expect([200], `SITE MPCOMPLETE ${uploadId}`, 0);
  }

  /** `SITE MPSTATUS`: the server's view of the upload for `remotePath`, or `null`. */
  async mpStatus(remotePath: string): Promise<MultipartStatus | null> {
    const r = await this.cmd(`SITE MPSTATUS ${remotePath}`);
    if (r.code === 450) return null;
    if (r.code !== 200) throw replyError(r.code, r.message);
    const i = r.message.indexOf('{');
    if (i < 0) throw new FTPFastError(`MPSTATUS reply missing JSON: "${r.message}"`);
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const j: any = JSON.parse(r.message.slice(i));
    return {
      uploadId: j.upload_id ?? '',
      remotePath: j.remote_path ?? '',
      totalSize: j.total_size ?? 0,
      partSize: j.part_size ?? 0,
      completedParts: j.completed_parts ?? [],
      contiguousOffset: j.contiguous_offset ?? 0,
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      parts: (j.parts ?? []).map((p: any) => ({
        partNumber: p.part_number,
        offset: p.offset,
        size: p.size,
        digest: p.digest ?? '',
        uploaded: !!p.uploaded,
      })),
    };
  }

  /** `SITE MPABORT`: aborts the upload for `remotePath` and returns its id. */
  async mpAbort(remotePath: string): Promise<string> {
    const r = await this.cmd(`SITE MPABORT ${remotePath}`);
    if (r.code === 450) throw new NoUploadError(`no active multipart upload for ${remotePath}`);
    if (r.code !== 200) throw replyError(r.code, r.message);
    return /upload_id=(\S+)/.exec(r.message)?.[1] ?? '';
  }
}

/** Parses a `FEAT` reply into feature name (upper-case) to arguments. @internal */
export function parseFeat(msg: string): Map<string, string> {
  const out = new Map<string, string>();
  for (const line of msg.split('\n')) {
    if (!line.startsWith(' ')) continue;
    const t = line.trim();
    const sp = t.indexOf(' ');
    const key = (sp < 0 ? t : t.slice(0, sp)).toUpperCase();
    out.set(key, sp < 0 ? '' : t.slice(sp + 1).trim());
  }
  return out;
}
