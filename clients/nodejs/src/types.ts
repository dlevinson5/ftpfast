/** Transfer mode reported in {@link TransferResult.mode}. */
export type TransferMode = 'multipart' | 'range' | 'stream';

/** One parsed line of a `LIST` response. */
export interface FileEntry {
  /** File or directory name (may contain spaces). */
  name: string;
  /** Size in bytes (`0` for directories if unreported). */
  size: number;
  /** `true` for directories. */
  isDirectory: boolean;
  /** `true` for symbolic links. */
  isSymlink: boolean;
  /** Modification time (UTC), or `null` if it could not be parsed. */
  modifiedTime: Date | null;
  /** The 10 character mode string, for example `-rw-r--r--`. */
  permissions: string;
  /** The unparsed `LIST` line. */
  raw: string;
}

/** Summary of one completed transfer. */
export interface TransferResult {
  /** `"upload"` or `"download"`. */
  direction: 'upload' | 'download';
  /** Local path (empty for in-memory transfers). */
  localPath: string;
  /** Remote path. */
  remotePath: string;
  /** The server's multipart upload id (empty unless `mode` is `"multipart"`). */
  uploadId: string;
  /** Number of bytes moved. */
  bytesTransferred: number;
  /** Number of parts or ranges (`1` for single streams). */
  parts: number;
  /** `"multipart"`, `"range"` or `"stream"`. */
  mode: TransferMode;
  /** Wall-clock duration in milliseconds. */
  durationMs: number;
  /** Average throughput in decimal megabytes per second. */
  throughputMBps: number;
}

/** One part of a server-side multipart upload. */
export interface PartInfo {
  partNumber: number;
  offset: number;
  size: number;
  /** `sha256:<hex>` digest of the part as stored by the server. */
  digest: string;
  uploaded: boolean;
}

/** The server's view of an in-flight multipart upload (`SITE MPSTATUS`). */
export interface MultipartStatus {
  uploadId: string;
  remotePath: string;
  totalSize: number;
  partSize: number;
  completedParts: number[];
  contiguousOffset: number;
  parts: PartInfo[];
}
