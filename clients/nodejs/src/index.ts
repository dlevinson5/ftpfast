/**
 * ftpfast Node.js (TypeScript) client SDK.
 *
 * The public API is the {@link FTPFast} controller configured with an
 * {@link FTPFastConfig}. See `docs/CLIENT_API_SPEC.md` for the language
 * independent specification that the Go, .NET and Node.js SDKs share.
 * @packageDocumentation
 */
export { FTPFast } from './ftpfast';
export {
  FTPFastConfig,
  TransferOptions,
  ProgressCallback,
  ResolvedConfig,
  defaultConfig,
} from './config';
export { FileEntry, TransferResult, TransferMode, MultipartStatus, PartInfo } from './types';
export {
  FTPFastError,
  ConfigError,
  AuthenticationError,
  TlsError,
  ReplyError,
  NotFoundError,
  NoUploadError,
  UnsupportedError,
  AbortedError,
} from './errors';
