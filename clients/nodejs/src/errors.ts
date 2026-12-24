/**
 * Error classes of the ftpfast SDK. Every error thrown by the SDK is an
 * instance of {@link FTPFastError}, so callers can catch broadly or narrowly
 * with `instanceof`.
 * @module
 */

/** Base class of every error thrown by the SDK. */
export class FTPFastError extends Error {
  /** The underlying error, if any. */
  readonly cause?: unknown;

  constructor(message: string, cause?: unknown) {
    super(message);
    this.name = new.target.name;
    if (cause !== undefined) this.cause = cause;
  }
}

/** The {@link FTPFastConfig} is invalid (bad port, unknown TLS version, unreadable password file). */
export class ConfigError extends FTPFastError {}

/** `USER`/`PASS` was rejected by the server. */
export class AuthenticationError extends FTPFastError {}

/** `AUTH TLS` was rejected or the TLS handshake / certificate verification failed. */
export class TlsError extends FTPFastError {}

/** The server answered with an unexpected FTP reply. */
export class ReplyError extends FTPFastError {
  /** The three digit FTP reply code. */
  readonly code: number;
  /** The reply text sent by the server. */
  readonly replyMessage: string;

  constructor(code: number, message: string) {
    super(`ftp ${code}: ${message}`);
    this.code = code;
    this.replyMessage = message;
  }
}

/** A `550` reply: the file does not exist or access was denied. A subtype of {@link ReplyError}. */
export class NotFoundError extends ReplyError {}

/** `SITE MPABORT` found no active multipart upload (`450`). */
export class NoUploadError extends FTPFastError {}

/** A multipart-only operation was attempted against a server that does not advertise `X-MP`. */
export class UnsupportedError extends FTPFastError {}

/** The caller cancelled the operation through an `AbortSignal`. */
export class AbortedError extends FTPFastError {
  constructor(message = 'operation aborted') {
    super(message);
  }
}

/** Builds the most specific {@link ReplyError} for a reply code. @internal */
export function replyError(code: number, message: string): ReplyError {
  let text = message;
  if (!text.includes('\n') && text.length >= 4 && /^\d{3}[ -]/.test(text)) text = text.slice(4);
  text = text.trim();
  return code === 550 ? new NotFoundError(code, text) : new ReplyError(code, text);
}

/** Errors that must never be retried. @internal */
export function isPermanent(err: unknown): boolean {
  return err instanceof AuthenticationError || err instanceof TlsError || err instanceof AbortedError;
}

/** Converts any thrown value into an {@link FTPFastError}. @internal */
export function toFTPFastError(err: unknown): FTPFastError {
  if (err instanceof FTPFastError) return err;
  const msg = err instanceof Error ? err.message : String(err);
  return new FTPFastError(msg, err);
}
