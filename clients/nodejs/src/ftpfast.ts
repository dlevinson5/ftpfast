import * as fs from 'fs';
import * as path from 'path';
import { FTPFastConfig, ResolvedConfig, TransferOptions, resolveConfig } from './config';
import {
  AbortedError,
  FTPFastError,
  NotFoundError,
  UnsupportedError,
  isPermanent,
  toFTPFastError,
} from './errors';
import { Session } from './session';
import { FileEntry, MultipartStatus, TransferResult } from './types';
import {
  BufferSource,
  FileSource,
  PartSpec,
  Source,
  Tracker,
  backoff,
  makeResult,
  parseListLine,
  planParts,
  runPool,
  sha256Range,
} from './util';

const RETRY_ATTEMPTS = 3;
const MIB = 1024 * 1024;

/**
 * The ftpfast client controller. It supports all standard FTP/FTPS operations
 * and the multipart delivery verbs (`SITE MPINIT`, `MPPART`, `MPCOMPLETE`,
 * `MPSTATUS`, `MPABORT`).
 *
 * The controller owns one control session for standard commands; control
 * operations are serialised internally. Transfer methods ({@link uploadFile},
 * {@link downloadFile}, {@link resumeUpload}, ...) open their own sessions and
 * may run concurrently with each other.
 *
 * @example
 * ```ts
 * const ff = new FTPFast({ host: 'files.example.com', username: 'alice', password: 'secret' });
 * try {
 *   const res = await ff.uploadFile('./master.mov', '/ingest/master.mov');
 *   console.log(res.mode, res.parts, res.durationMs);
 * } finally {
 *   await ff.close();
 * }
 * ```
 */
export class FTPFast {
  private readonly cfg: ResolvedConfig;
  private ctl?: Session;
  private chain: Promise<unknown> = Promise.resolve();

  /**
   * Validates the configuration and applies defaults. No network connection
   * is made until the first operation (or {@link connect}).
   * @throws {@link ConfigError} when the configuration is invalid.
   */
  constructor(config: FTPFastConfig = {}) {
    this.cfg = resolveConfig(config);
  }

  /** The effective (validated and normalised) configuration. It includes the password; do not log it. */
  get config(): Readonly<ResolvedConfig> {
    return this.cfg;
  }

  // ---------------------------------------------------------------- control session

  private withControl<T>(fn: (s: Session) => Promise<T>): Promise<T> {
    const run = async (): Promise<T> => {
      try {
        if (!this.ctl || this.ctl.broken) {
          this.ctl?.destroy();
          this.ctl = await Session.open(this.cfg);
        }
        const s = this.ctl;
        try {
          return await fn(s);
        } finally {
          if (s.broken) {
            s.destroy();
            if (this.ctl === s) this.ctl = undefined;
          }
        }
      } catch (e) {
        throw toFTPFastError(e);
      }
    };
    const p = this.chain.then(run, run);
    this.chain = p.catch(() => undefined);
    return p;
  }

  /** Opens and authenticates the control session. Optional: every operation connects on demand. */
  async connect(): Promise<void> {
    await this.withControl(async () => undefined);
  }

  /**
   * Sends `QUIT` (best effort) and releases the control session. Idempotent;
   * the controller can be reused afterwards (it reconnects lazily).
   */
  async close(): Promise<void> {
    const run = async (): Promise<void> => {
      const s = this.ctl;
      this.ctl = undefined;
      await s?.close();
    };
    const p = this.chain.then(run, run);
    this.chain = p.catch(() => undefined);
    await p;
  }

  /** Whether a control session is currently open. */
  isConnected(): boolean {
    return !!this.ctl && !this.ctl.broken;
  }

  /** The parsed `FEAT` response (upper-cased feature name to its arguments). */
  async features(): Promise<Record<string, string>> {
    return this.withControl(async (s) => Object.fromEntries(s.feats));
  }

  /** Whether the server advertised the `X-MP` multipart extension. */
  async supportsMultipart(): Promise<boolean> {
    return this.withControl(async (s) => s.hasXMP());
  }

  /** Sends `NOOP`, verifying the control connection and keeping it alive. */
  async noop(): Promise<void> {
    await this.withControl((s) => s.expect([200], 'NOOP'));
  }

  // ---------------------------------------------------------------- standard FTP operations

  /** Returns the current working directory (`PWD`). */
  async pwd(): Promise<string> {
    return this.withControl((s) => s.pwd());
  }

  /** Changes the working directory (`CWD`). */
  async cwd(remotePath: string): Promise<void> {
    await this.withControl((s) => s.expect([250], `CWD ${remotePath}`));
  }

  /** Changes to the parent directory (`CDUP`). */
  async cdup(): Promise<void> {
    await this.withControl((s) => s.expect([250], 'CDUP'));
  }

  /** Returns the parsed `LIST` entries of `remotePath` (the working directory when empty). */
  async list(remotePath = ''): Promise<FileEntry[]> {
    return this.withControl(async (s) => {
      const now = new Date();
      return (await s.listing('LIST', remotePath)).map((l) => parseListLine(l, now));
    });
  }

  /** Returns the bare names of the entries of `remotePath` (`NLST`). */
  async listNames(remotePath = ''): Promise<string[]> {
    return this.withControl((s) => s.listing('NLST', remotePath));
  }

  /** Creates a single directory (`MKD`). */
  async mkdir(remotePath: string): Promise<void> {
    await this.withControl((s) => s.expect([257], `MKD ${remotePath}`));
  }

  /** Creates `remotePath` and any missing parents; existing directories are tolerated. */
  async mkdirAll(remotePath: string): Promise<void> {
    await this.withControl((s) => s.mkdirAll(remotePath));
  }

  /** Removes an empty directory (`RMD`). */
  async rmdir(remotePath: string): Promise<void> {
    await this.withControl((s) => s.expect([250], `RMD ${remotePath}`));
  }

  /** Removes a file (`DELE`). */
  async delete(remotePath: string): Promise<void> {
    await this.withControl((s) => s.expect([250], `DELE ${remotePath}`));
  }

  /** Moves a remote file or directory (`RNFR` + `RNTO`). */
  async rename(from: string, to: string): Promise<void> {
    await this.withControl(async (s) => {
      await s.expect([350], `RNFR ${from}`);
      await s.expect([250], `RNTO ${to}`);
    });
  }

  /** Returns the size in bytes of a remote file (`SIZE`). */
  async size(remotePath: string): Promise<number> {
    return this.withControl((s) => s.size(remotePath));
  }

  /** Returns the modification time (UTC) of a remote file (`MDTM`). */
  async modifiedTime(remotePath: string): Promise<Date> {
    return this.withControl((s) => s.mdtm(remotePath));
  }

  /** Whether `remotePath` is an existing remote file or directory. */
  async exists(remotePath: string): Promise<boolean> {
    return this.withControl(async (s) => {
      try {
        await s.size(remotePath);
        return true;
      } catch {
        /* not a file; try a directory */
      }
      const wd = await s.pwd();
      try {
        await s.expect([250], `CWD ${remotePath}`);
      } catch {
        return false;
      }
      await s.expect([250], `CWD ${wd}`);
      return true;
    });
  }

  // ---------------------------------------------------------------- multipart status / abort

  /**
   * Returns the server's view of the in-flight multipart upload for
   * `remotePath` (`SITE MPSTATUS`), or `null` when there is none or the server
   * does not support multipart.
   */
  async multipartStatus(remotePath: string): Promise<MultipartStatus | null> {
    return this.withControl(async (s) => (s.hasXMP() ? s.mpStatus(remotePath) : null));
  }

  /**
   * Aborts the in-flight multipart upload for `remotePath` (`SITE MPABORT`)
   * and returns its upload id.
   * @throws `NoUploadError` when nothing is in flight.
   * @throws {@link UnsupportedError} when the server lacks the `X-MP` extension.
   */
  async multipartAbort(remotePath: string): Promise<string> {
    return this.withControl(async (s) => {
      if (!s.hasXMP()) throw new UnsupportedError('the server does not advertise the X-MP multipart extension');
      return s.mpAbort(remotePath);
    });
  }

  // ---------------------------------------------------------------- transfers

  private multipartAllowed(opts: TransferOptions | undefined, upload: boolean): boolean {
    if (this.cfg.disableMultipart) return false;
    if (opts?.multipart === false) return false;
    return !upload || this.cfg.useXmpExtensions;
  }

  private tracker(opts: TransferOptions | undefined, total: number): Tracker {
    return new Tracker(opts?.onProgress ?? this.cfg.onProgress, total);
  }

  private async guard<T>(opts: TransferOptions | undefined, fn: () => Promise<T>): Promise<T> {
    try {
      if (opts?.signal?.aborted) throw new AbortedError();
      return await fn();
    } catch (e) {
      if (opts?.signal?.aborted) throw new AbortedError();
      throw toFTPFastError(e);
    }
  }

  /**
   * Uploads a local file to `remotePath`. Uses parallel multipart parts
   * (`SITE MPINIT`/`MPPART`/`MPCOMPLETE`) when the configuration, the options
   * and the server allow it, and a plain single-stream `STOR` otherwise.
   *
   * If a multipart upload fails it is left on the server so that
   * {@link resumeUpload} can continue it; use {@link multipartAbort} to discard it.
   */
  async uploadFile(localPath: string, remotePath: string, options?: TransferOptions): Promise<TransferResult> {
    return this.guard(options, async () => {
      const src = await FileSource.open(localPath);
      return this.upload(src, localPath, remotePath, options);
    });
  }

  /** Uploads an in-memory buffer to `remotePath`, with the same multipart rules as {@link uploadFile}. */
  async uploadBytes(data: Uint8Array, remotePath: string, options?: TransferOptions): Promise<TransferResult> {
    return this.guard(options, () => this.upload(new BufferSource(data), '', remotePath, options));
  }

  private async upload(src: Source, localPath: string, remotePath: string, opts?: TransferOptions): Promise<TransferResult> {
    const start = Date.now();
    const total = src.size;
    const prog = this.tracker(opts, total);
    const primary = await Session.open(this.cfg, opts?.signal);
    let uploadId = '';
    let partSize = 0;
    try {
      if (!this.multipartAllowed(opts, true) || !primary.hasXMP()) {
        await primary.stor(remotePath, 0, src.read(0, total), (n) => prog.add(n));
        prog.finish();
        return makeResult('upload', localPath, remotePath, '', 'stream', total, 1, start);
      }
      // MPINIT on a dedicated session that is then closed: an idle control session would hit the server idle timeout.
      ({ uploadId, partSize } = await primary.mpInit(this.cfg.partSizeMiB * MIB, total, remotePath));
    } finally {
      await primary.close();
    }
    const parts = planParts(total, partSize);
    await this.uploadParts(src, uploadId, remotePath, parts, prog, opts?.signal);
    await this.completeUpload(uploadId, opts?.signal);
    prog.finish();
    return makeResult('upload', localPath, remotePath, uploadId, 'multipart', total, parts.length, start);
  }

  private async uploadParts(
    src: Source,
    uploadId: string,
    remotePath: string,
    todo: PartSpec[],
    prog: Tracker,
    signal?: AbortSignal,
  ): Promise<void> {
    await runPool(todo, this.cfg.uploadConcurrency, signal, (sig) => {
      let session: Session | undefined;
      return {
        run: async (p: PartSpec): Promise<void> => {
          const { hex, bytes } = await sha256Range(src, p.offset, p.size);
          if (bytes !== p.size) throw new FTPFastError(`source changed size: part ${p.number} read ${bytes} of ${p.size} bytes`);
          let lastErr: unknown;
          for (let attempt = 0; attempt < RETRY_ATTEMPTS; attempt++) {
            if (sig.aborted) throw new AbortedError();
            try {
              session ??= await Session.open(this.cfg, sig);
              await session.mpPartStor(uploadId, p.number, p.size, hex, remotePath, src.read(p.offset, p.size));
              prog.add(p.size);
              return;
            } catch (e) {
              lastErr = e;
              session?.destroy();
              session = undefined;
              if (sig.aborted || isPermanent(e)) throw e;
              await backoff(attempt, sig);
            }
          }
          throw new FTPFastError(`part ${p.number} failed after ${RETRY_ATTEMPTS} attempts: ${(lastErr as Error)?.message}`, lastErr);
        },
        close: async (): Promise<void> => {
          await session?.close();
        },
      };
    });
  }

  private async completeUpload(uploadId: string, signal?: AbortSignal): Promise<void> {
    let err: unknown;
    for (let attempt = 0; attempt < RETRY_ATTEMPTS; attempt++) {
      let s: Session | undefined;
      try {
        s = await Session.open(this.cfg, signal);
        await s.mpComplete(uploadId);
        return;
      } catch (e) {
        err = e;
        if (isPermanent(e) || e instanceof NotFoundError || signal?.aborted) break;
        await backoff(attempt, signal);
      } finally {
        await s?.close();
      }
    }
    throw err;
  }

  /**
   * Continues an interrupted multipart upload of `localPath` to `remotePath`.
   * It asks the server which parts it already holds (`SITE MPSTATUS`),
   * re-verifies them against the local bytes by SHA-256, uploads only the
   * missing or changed parts and commits with `SITE MPCOMPLETE`. If no matching
   * upload is in flight a fresh upload is started. Without multipart support it
   * continues a plain upload with `REST` when the server allows it.
   */
  async resumeUpload(localPath: string, remotePath: string, options?: TransferOptions): Promise<TransferResult> {
    return this.guard(options, async () => {
      const start = Date.now();
      const src = await FileSource.open(localPath);
      const total = src.size;
      const signal = options?.signal;
      const primary = await Session.open(this.cfg, signal);
      let rep: MultipartStatus | null;
      try {
        if (!this.multipartAllowed(options, true) || !primary.hasXMP()) {
          let restOff = 0;
          if (primary.hasRestStream()) {
            try {
              const rs = await primary.size(remotePath);
              if (rs > 0 && rs <= total) restOff = rs;
            } catch {
              /* start from the beginning */
            }
          }
          const prog = this.tracker(options, total);
          prog.add(restOff);
          if (restOff < total) await primary.stor(remotePath, restOff, src.read(restOff, total - restOff), (n) => prog.add(n));
          prog.finish();
          return makeResult('upload', localPath, remotePath, '', 'stream', total, 1, start);
        }
        rep = await primary.mpStatus(remotePath);
      } finally {
        await primary.close();
      }
      if (!rep || rep.partSize <= 0 || rep.totalSize !== total) return this.upload(src, localPath, remotePath, options);

      const have = new Map<number, string>();
      for (const p of rep.parts) if (p.uploaded) have.set(p.partNumber, p.digest.replace(/^sha256:/, ''));
      const prog = this.tracker(options, total);
      const parts = planParts(total, rep.partSize);
      const todo: PartSpec[] = [];
      for (const p of parts) {
        const { hex, bytes } = await sha256Range(src, p.offset, p.size);
        if (bytes === p.size && have.get(p.number) === hex) prog.add(p.size);
        else todo.push(p);
      }
      await this.uploadParts(src, rep.uploadId, remotePath, todo, prog, signal);
      await this.completeUpload(rep.uploadId, signal);
      prog.finish();
      return makeResult('upload', localPath, remotePath, rep.uploadId, 'multipart', total, parts.length, start);
    });
  }

  /**
   * Downloads `remotePath` to `localPath`, creating missing parent
   * directories. Uses parallel `REST` + `RETR` ranges when allowed and the
   * server supports `REST STREAM`, and a single `RETR` stream otherwise. The
   * data is written to `localPath + ".ftpfast.part"` and renamed once complete.
   * @throws {@link NotFoundError} when the remote file does not exist.
   */
  async downloadFile(remotePath: string, localPath: string, options?: TransferOptions): Promise<TransferResult> {
    return this.guard(options, async () => {
      const start = Date.now();
      const signal = options?.signal;
      await fs.promises.mkdir(path.dirname(path.resolve(localPath)), { recursive: true });
      const partPath = localPath + '.ftpfast.part';
      const multipart = this.multipartAllowed(options, false);

      const primary = await Session.open(this.cfg, signal);
      let total = -1;
      let parallel = false;
      const partSize = this.cfg.partSizeMiB * MIB;
      try {
        try {
          total = await primary.size(remotePath);
        } catch (e) {
          if (multipart && (e instanceof NotFoundError || isPermanent(e))) throw e;
        }
        parallel = multipart && total > partSize && primary.hasRestStream() && this.cfg.downloadConcurrency > 1;
        if (!parallel) {
          const prog = this.tracker(options, total);
          const fh = await fs.promises.open(partPath, 'w');
          let n = 0;
          try {
            n = await primary.retr(remotePath, 0, -1, async (chunk, pos) => {
              await fh.write(chunk, 0, chunk.length, pos);
              prog.add(chunk.length);
            });
            await fh.sync();
          } catch (e) {
            await fh.close();
            await fs.promises.rm(partPath, { force: true });
            throw e;
          }
          await fh.close();
          await fs.promises.rename(partPath, localPath);
          prog.finish();
          return makeResult('download', localPath, remotePath, '', 'stream', n, 1, start);
        }
      } finally {
        await primary.close();
      }

      const prog = this.tracker(options, total);
      const parts = planParts(total, partSize);
      const fh = await fs.promises.open(partPath, 'w');
      try {
        await fh.truncate(total);
        await runPool(parts, this.cfg.downloadConcurrency, signal, (sig) => {
          let session: Session | undefined;
          return {
            run: (p: PartSpec): Promise<void> => this.downloadOnePart(sig, () => session, (s) => (session = s), fh, remotePath, total, p, prog),
            close: async (): Promise<void> => {
              await session?.close();
            },
          };
        });
        await fh.sync();
      } catch (e) {
        await fh.close();
        await fs.promises.rm(partPath, { force: true });
        throw e;
      }
      await fh.close();
      const st = await fs.promises.stat(partPath);
      if (st.size !== total) throw new FTPFastError(`downloaded size mismatch for ${remotePath}`);
      await fs.promises.rename(partPath, localPath);
      prog.finish();
      return makeResult('download', localPath, remotePath, '', 'range', total, parts.length, start);
    });
  }

  private async downloadOnePart(
    sig: AbortSignal,
    getSession: () => Session | undefined,
    setSession: (s: Session | undefined) => void,
    fh: fs.promises.FileHandle,
    remotePath: string,
    total: number,
    p: PartSpec,
    prog: Tracker,
  ): Promise<void> {
    const length = p.offset + p.size === total ? -1 : p.size; // final range: read to EOF for a clean 226
    let lastErr: unknown;
    for (let attempt = 0; attempt < RETRY_ATTEMPTS; attempt++) {
      if (sig.aborted) throw new AbortedError();
      try {
        let s = getSession();
        if (!s) {
          s = await Session.open(this.cfg, sig);
          setSession(s);
        }
        const n = await s.retr(remotePath, p.offset, length, async (chunk, pos) => {
          await fh.write(chunk, 0, chunk.length, p.offset + pos);
        });
        if (n !== p.size) throw new FTPFastError(`range ${p.number}: got ${n} of ${p.size} bytes`);
        prog.add(p.size);
        return;
      } catch (e) {
        lastErr = e;
        getSession()?.destroy();
        setSession(undefined);
        if (sig.aborted || isPermanent(e) || e instanceof NotFoundError) throw e;
        await backoff(attempt, sig);
      }
    }
    throw new FTPFastError(`range ${p.number} failed after ${RETRY_ATTEMPTS} attempts: ${(lastErr as Error)?.message}`, lastErr);
  }

  /**
   * Downloads `remotePath` into memory using a single stream. Intended for
   * small files; use {@link downloadFile} for large ones.
   */
  async downloadBytes(remotePath: string, options?: TransferOptions): Promise<{ data: Buffer; result: TransferResult }> {
    return this.guard(options, async () => {
      const start = Date.now();
      const s = await Session.open(this.cfg, options?.signal);
      try {
        let total = -1;
        try {
          total = await s.size(remotePath);
        } catch {
          /* progress total stays unknown */
        }
        const prog = this.tracker(options, total);
        const chunks: Buffer[] = [];
        const n = await s.retr(remotePath, 0, -1, async (chunk) => {
          chunks.push(Buffer.from(chunk));
          prog.add(chunk.length);
        });
        prog.finish();
        return { data: Buffer.concat(chunks), result: makeResult('download', '', remotePath, '', 'stream', n, 1, start) };
      } finally {
        await s.close();
      }
    });
  }
}
