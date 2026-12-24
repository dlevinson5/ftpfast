import * as fs from 'fs';
import { ConfigError } from './errors';

/**
 * Receives cumulative transfer progress.
 * @param done  bytes transferred so far (never decreases)
 * @param total size of the transfer in bytes, or `-1` when unknown
 */
export type ProgressCallback = (done: number, total: number) => void;

/**
 * Every setting of the ftpfast client. All properties are optional and take
 * the default shown; each corresponds to an option of the `ftpfast` command
 * line client.
 */
export interface FTPFastConfig {
  /** Server host name or IP address. @defaultValue `"127.0.0.1"` */
  host?: string;
  /** Control connection port (1..65535). @defaultValue `2121` */
  port?: number;
  /** Login name. @defaultValue `""` */
  username?: string;
  /**
   * Login password. When empty, `passwordFile` is read, and then the
   * `FTPFAST_PASSWORD` environment variable.
   * @defaultValue `""`
   */
  password?: string;
  /** Path of a file that holds the password (trailing newline trimmed). */
  passwordFile?: string;
  /** Use explicit FTPS (`AUTH TLS`, `PBSZ 0`, `PROT P`). @defaultValue `true` */
  tls?: boolean;
  /** Minimum TLS version, `"1.2"` or `"1.3"`. @defaultValue `"1.2"` */
  tlsMinVersion?: '1.2' | '1.3';
  /** Skip TLS certificate verification (self-signed test servers). @defaultValue `false` */
  insecureSkipVerify?: boolean;
  /** Multipart part size in MiB, clamped to 5..5120. @defaultValue `16` */
  partSizeMiB?: number;
  /** Number of parallel part uploads. @defaultValue `16` */
  uploadConcurrency?: number;
  /** Number of parallel range downloads. @defaultValue `16` */
  downloadConcurrency?: number;
  /** Force plain single-stream `STOR`/`RETR` in both directions. @defaultValue `false` */
  disableMultipart?: boolean;
  /** Allow uploads to use the `X-MP` verbs when the server advertises them. @defaultValue `true` */
  useXmpExtensions?: boolean;
  /** Connect, TLS handshake and per-command reply timeout in milliseconds. @defaultValue `30000` */
  timeoutMs?: number;
  /** Called as transfers progress. A per-call {@link TransferOptions.onProgress} overrides it. */
  onProgress?: ProgressCallback;
}

/** A {@link FTPFastConfig} with every default applied and validated. */
export type ResolvedConfig = Required<Omit<FTPFastConfig, 'passwordFile' | 'onProgress'>> & {
  passwordFile: string;
  onProgress?: ProgressCallback;
};

/** Optional per-call overrides for transfer methods. */
export interface TransferOptions {
  /**
   * `false` forces single-stream transfer for this call. Leaving it unset (or
   * `true`) follows the controller configuration; multipart can never be
   * forced on a server without `X-MP`.
   */
  multipart?: boolean;
  /** Overrides {@link FTPFastConfig.onProgress} for this call. */
  onProgress?: ProgressCallback;
  /** Cancels the transfer; the returned promise rejects with `AbortedError`. */
  signal?: AbortSignal;
}

/** Default part size and bounds, in MiB. */
export const MIN_PART_SIZE_MIB = 5;
export const MAX_PART_SIZE_MIB = 5120;
export const DEFAULT_PART_SIZE_MIB = 16;
export const DEFAULT_CONCURRENCY = 16;
export const DEFAULT_TIMEOUT_MS = 30000;

/** Returns a complete {@link FTPFastConfig} populated with the default settings. */
export function defaultConfig(): Required<Omit<FTPFastConfig, 'passwordFile' | 'onProgress'>> {
  return {
    host: '127.0.0.1',
    port: 2121,
    username: '',
    password: '',
    tls: true,
    tlsMinVersion: '1.2',
    insecureSkipVerify: false,
    partSizeMiB: DEFAULT_PART_SIZE_MIB,
    uploadConcurrency: DEFAULT_CONCURRENCY,
    downloadConcurrency: DEFAULT_CONCURRENCY,
    disableMultipart: false,
    useXmpExtensions: true,
    timeoutMs: DEFAULT_TIMEOUT_MS,
  };
}

/**
 * Validates `input` and applies defaults.
 * @throws {@link ConfigError} for an invalid port, TLS version or unreadable password file.
 * @internal
 */
export function resolveConfig(input: FTPFastConfig = {}): ResolvedConfig {
  const d = defaultConfig();
  const pick = <T>(v: T | undefined | null, fallback: T): T => (v === undefined || v === null ? fallback : v);

  const host = pick(input.host, d.host) || d.host;
  const port = pick(input.port, d.port) || d.port;
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    throw new ConfigError(`invalid port ${port}`);
  }
  const ver = String(pick(input.tlsMinVersion, d.tlsMinVersion) || d.tlsMinVersion);
  if (ver !== '1.2' && ver !== '1.3') {
    throw new ConfigError(`unsupported tlsMinVersion "${ver}" (use "1.2" or "1.3")`);
  }

  let partSizeMiB = Math.floor(pick(input.partSizeMiB, d.partSizeMiB));
  if (!(partSizeMiB > 0)) partSizeMiB = DEFAULT_PART_SIZE_MIB;
  partSizeMiB = Math.min(MAX_PART_SIZE_MIB, Math.max(MIN_PART_SIZE_MIB, partSizeMiB));

  const positive = (v: number | undefined, fallback: number): number => {
    const n = Math.floor(pick(v, fallback));
    return n > 0 ? n : fallback;
  };

  let password = pick(input.password, '');
  const passwordFile = pick(input.passwordFile, '');
  if (!password && passwordFile) {
    try {
      password = fs.readFileSync(passwordFile, 'utf8').replace(/[\r\n]+$/, '');
    } catch (e) {
      throw new ConfigError(`cannot read passwordFile: ${(e as Error).message}`, e);
    }
  }
  if (!password) password = process.env.FTPFAST_PASSWORD ?? '';

  return {
    host,
    port,
    username: pick(input.username, ''),
    password,
    passwordFile,
    tls: pick(input.tls, d.tls),
    tlsMinVersion: ver,
    insecureSkipVerify: pick(input.insecureSkipVerify, d.insecureSkipVerify),
    partSizeMiB,
    uploadConcurrency: positive(input.uploadConcurrency, DEFAULT_CONCURRENCY),
    downloadConcurrency: positive(input.downloadConcurrency, DEFAULT_CONCURRENCY),
    disableMultipart: pick(input.disableMultipart, d.disableMultipart),
    useXmpExtensions: pick(input.useXmpExtensions, d.useXmpExtensions),
    timeoutMs: positive(input.timeoutMs, DEFAULT_TIMEOUT_MS),
    onProgress: input.onProgress,
  };
}
