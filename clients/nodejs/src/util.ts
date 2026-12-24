import { createHash } from 'crypto';
import { setMaxListeners } from 'events';
import * as fs from 'fs';
import { Readable } from 'stream';
import { AbortedError } from './errors';
import { ProgressCallback } from './config';
import { FileEntry, TransferMode, TransferResult } from './types';

/** @internal */
export const MIB = 1024 * 1024;

/** @internal */
export interface PartSpec {
  number: number;
  offset: number;
  size: number;
}

/** Partitions `[0,total)` into 1-indexed parts of `partSize` bytes. @internal */
export function planParts(total: number, partSize: number): PartSpec[] {
  const parts: PartSpec[] = [];
  if (total <= 0 || partSize <= 0) return parts;
  const n = Math.ceil(total / partSize);
  let offset = 0;
  for (let i = 1; i <= n; i++) {
    const size = Math.min(partSize, total - offset);
    parts.push({ number: i, offset, size });
    offset += size;
  }
  return parts;
}

/** Serialises progress callbacks and keeps `done` monotonic. @internal */
export class Tracker {
  private done = 0;
  private last = -1;

  constructor(
    private readonly cb: ProgressCallback | undefined,
    readonly total: number,
  ) {}

  add(n: number): void {
    if (n <= 0) return;
    this.done += n;
    if (this.total >= 0 && this.done > this.total) this.done = this.total;
    this.emit(this.done, this.total);
  }

  /** Emits the final `(total,total)` callback unless it was already reported. */
  finish(): void {
    const total = this.total < 0 ? this.done : this.total;
    if (this.last !== total) this.emit(total, total);
  }

  private emit(done: number, total: number): void {
    this.last = done;
    if (!this.cb) return;
    try {
      this.cb(done, total);
    } catch {
      /* a failing progress callback must never break a transfer */
    }
  }
}

/** Builds a {@link TransferResult}. @internal */
export function makeResult(
  direction: 'upload' | 'download',
  localPath: string,
  remotePath: string,
  uploadId: string,
  mode: TransferMode,
  bytes: number,
  parts: number,
  startedAt: number,
): TransferResult {
  const durationMs = Date.now() - startedAt;
  return {
    direction,
    localPath,
    remotePath,
    uploadId,
    bytesTransferred: bytes,
    parts,
    mode,
    durationMs,
    throughputMBps: durationMs > 0 ? bytes / 1e6 / (durationMs / 1000) : 0,
  };
}

/** A readable source of bytes that can be read by range. @internal */
export interface Source {
  readonly size: number;
  /** Streams `[offset, offset+length)`. */
  read(offset: number, length: number): Readable;
  close(): Promise<void>;
}

/** @internal */
export class FileSource implements Source {
  private constructor(
    private readonly path: string,
    readonly size: number,
  ) {}

  static async open(path: string): Promise<FileSource> {
    const st = await fs.promises.stat(path);
    if (st.isDirectory()) throw new Error(`${path} is a directory`);
    return new FileSource(path, st.size);
  }

  read(offset: number, length: number): Readable {
    if (length <= 0) return Readable.from([]);
    return fs.createReadStream(this.path, { start: offset, end: offset + length - 1, highWaterMark: 256 * 1024 });
  }

  async close(): Promise<void> {
    /* files are opened per read */
  }
}

/** @internal */
export class BufferSource implements Source {
  readonly size: number;
  constructor(private readonly buf: Uint8Array) {
    this.size = buf.length;
  }

  read(offset: number, length: number): Readable {
    if (length <= 0) return Readable.from([]);
    return Readable.from([Buffer.from(this.buf.buffer, this.buf.byteOffset + offset, length)], { objectMode: false });
  }

  async close(): Promise<void> {
    /* nothing to release */
  }
}

/** SHA-256 (lowercase hex) of `[offset, offset+length)` of `src`. @internal */
export async function sha256Range(src: Source, offset: number, length: number): Promise<{ hex: string; bytes: number }> {
  const h = createHash('sha256');
  let bytes = 0;
  for await (const chunk of src.read(offset, length)) {
    h.update(chunk as Buffer);
    bytes += (chunk as Buffer).length;
  }
  return { hex: h.digest('hex'), bytes };
}

/** Resolves after `ms` milliseconds or rejects with {@link AbortedError} when `signal` fires. @internal */
export function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(new AbortedError());
    const t = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = (): void => {
      clearTimeout(t);
      reject(new AbortedError());
    };
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}

/** Exponential backoff with jitter: 150ms base, doubling, plus up to 100ms. @internal */
export function backoff(attempt: number, signal?: AbortSignal): Promise<void> {
  return sleep((150 << attempt) + Math.floor(Math.random() * 100), signal);
}

/** A pool worker owning per-worker state such as a session. @internal */
export interface Worker<T> {
  run(item: T): Promise<void>;
  close(): Promise<void>;
}

/**
 * Runs `items` on `concurrency` workers. The first error cancels the other
 * workers (through the signal handed to `factory`) and is rethrown; a parent
 * abort rejects with {@link AbortedError}.
 * @internal
 */
export async function runPool<T>(
  items: T[],
  concurrency: number,
  parent: AbortSignal | undefined,
  factory: (signal: AbortSignal) => Worker<T>,
): Promise<void> {
  if (items.length === 0) return;
  const ctl = new AbortController();
  // Every worker session listens to this signal; the default limit of 10 listeners would warn with 16 workers.
  setMaxListeners(0, ctl.signal);
  const onParentAbort = (): void => ctl.abort();
  if (parent?.aborted) throw new AbortedError();
  parent?.addEventListener('abort', onParentAbort, { once: true });

  let next = 0;
  let failed = false;
  let firstErr: unknown;
  const n = Math.min(concurrency, items.length);
  const run = async (): Promise<void> => {
    const w = factory(ctl.signal);
    try {
      while (!ctl.signal.aborted) {
        const i = next++;
        if (i >= items.length) break;
        try {
          await w.run(items[i]);
        } catch (e) {
          if (!failed) {
            failed = true;
            firstErr = e;
          }
          ctl.abort();
        }
      }
    } finally {
      await w.close();
    }
  };
  try {
    await Promise.all(Array.from({ length: n }, run));
  } finally {
    parent?.removeEventListener('abort', onParentAbort);
  }
  if (parent?.aborted) throw new AbortedError();
  if (failed) throw firstErr;
}

const LIST_RE =
  /^([\-dlcbps])([rwxsStT\-]{9})[+@.]?\s+\d+\s+\S+\s+\S+\s+(\d+)\s+(\w{3})\s+(\d{1,2})\s+(\d{2}:\d{2}|\d{4})\s(.+)$/;
const MONTHS = ['jan', 'feb', 'mar', 'apr', 'may', 'jun', 'jul', 'aug', 'sep', 'oct', 'nov', 'dec'];

/** Parses a Unix style `LIST` line; unparseable lines keep `name = raw`. @internal */
export function parseListLine(line: string, now: Date = new Date()): FileEntry {
  const entry: FileEntry = {
    name: line,
    size: 0,
    isDirectory: false,
    isSymlink: false,
    modifiedTime: null,
    permissions: '',
    raw: line,
  };
  const m = LIST_RE.exec(line);
  if (!m) return entry;
  entry.permissions = m[1] + m[2];
  entry.isDirectory = m[1] === 'd';
  entry.isSymlink = m[1] === 'l';
  entry.size = Number(m[3]);
  entry.name = m[7];
  if (entry.isSymlink) {
    const i = entry.name.indexOf(' -> ');
    if (i >= 0) entry.name = entry.name.slice(0, i);
  }
  entry.modifiedTime = parseListTime(m[4], Number(m[5]), m[6], now);
  return entry;
}

function parseListTime(mon: string, day: number, timeOrYear: string, now: Date): Date | null {
  const month = MONTHS.indexOf(mon.toLowerCase());
  if (month < 0) return null;
  if (timeOrYear.includes(':')) {
    const [hh, mm] = timeOrYear.split(':').map(Number);
    let t = new Date(Date.UTC(now.getUTCFullYear(), month, day, hh, mm));
    if (t.getTime() > now.getTime() + 24 * 3600 * 1000) t = new Date(Date.UTC(now.getUTCFullYear() - 1, month, day, hh, mm));
    return t;
  }
  return new Date(Date.UTC(Number(timeOrYear), month, day));
}
