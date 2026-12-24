/**
 * Uploads a large file to an ftpfast server twice, once as a plain
 * single-stream FTP upload and once with ftpfast's multipart delivery, and
 * compares the elapsed times.
 *
 * Configuration comes from environment variables (all optional):
 *
 *   FTPFAST_HOST         server host                 (default 127.0.0.1)
 *   FTPFAST_PORT         server port                 (default 2121)
 *   FTPFAST_USER         user name                   (default test)
 *   FTPFAST_PASSWORD     password                    (default password)
 *   FTPFAST_INSECURE     0 = verify the TLS certificate (default 1: the test
 *                        server uses a self-signed certificate)
 *   FTPFAST_NO_TLS       1 = plain FTP, no TLS       (default 0)
 *   FTPFAST_REMOTE_DIR   remote folder for the uploads       (default /uploads)
 *   FTPFAST_FILE_MB      size of the test file in MB (default 500)
 *   FTPFAST_PART_MIB     multipart part size in MiB  (default 16)
 *   FTPFAST_CONCURRENCY  parallel part uploads       (default 16)
 *
 * Run it with:  npm start
 */
import { randomBytes } from 'crypto';
import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import { FTPFast, FTPFastConfig, ProgressCallback } from '@dlevinson5/ftpfast';

const env = (key: string, def: string): string => process.env[key] || def;
const envInt = (key: string, def: number): number => {
  const n = Number.parseInt(process.env[key] ?? '', 10);
  return n > 0 ? n : def;
};

/** Writes `sizeMB` megabytes of random data (a 4 MiB random block repeated) to a temporary file. */
async function makeTestFile(sizeMB: number): Promise<string> {
  const file = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'ftpfast-example-')), 'test.bin');
  const block = randomBytes(4 * 1024 * 1024);
  const fh = await fs.promises.open(file, 'w');
  try {
    let remaining = sizeMB * 1_000_000;
    while (remaining > 0) {
      const n = Math.min(block.length, remaining);
      await fh.write(block, 0, n);
      remaining -= n;
    }
  } finally {
    await fh.close();
  }
  return file;
}

/** A progress callback that redraws one line at most four times a second. */
function progressPrinter(): ProgressCallback {
  let last = 0;
  return (done, total) => {
    const now = Date.now();
    if (now - last < 250 && done < total) return;
    last = now;
    process.stdout.write(
      `\r      ${((100 * done) / total).toFixed(1).padStart(6)}%  ${(done / 1e6).toFixed(1).padStart(7)} / ${(total / 1e6).toFixed(1)} MB`,
    );
  };
}

async function main(): Promise<void> {
  const config: FTPFastConfig = {
    host: env('FTPFAST_HOST', '127.0.0.1'),
    port: envInt('FTPFAST_PORT', 2121),
    username: env('FTPFAST_USER', 'test'),
    password: env('FTPFAST_PASSWORD', 'password'),
    insecureSkipVerify: process.env.FTPFAST_INSECURE !== '0',
    tls: process.env.FTPFAST_NO_TLS !== '1',
    partSizeMiB: envInt('FTPFAST_PART_MIB', 16),
    uploadConcurrency: envInt('FTPFAST_CONCURRENCY', 16),
  };
  const sizeMB = envInt('FTPFAST_FILE_MB', 500);
  const ff = new FTPFast(config);

  console.log('ftpfast upload comparison (Node.js SDK)');
  console.log(`server : ${config.host}:${config.port} (user ${config.username}, TLS ${config.tls})`);
  console.log(`file   : ${sizeMB} MB of random data`);

  const stamp = Math.floor(Date.now() / 1000);
  const remoteDir = env('FTPFAST_REMOTE_DIR', '/uploads').replace(/\/+$/, '');
  const remoteStream = `${remoteDir}/ftpfast-example-${stamp}-stream.bin`;
  const remoteMulti = `${remoteDir}/ftpfast-example-${stamp}-multipart.bin`;
  let local = '';
  try {
    await ff.connect();
    console.log(`server supports multipart (X-MP): ${await ff.supportsMultipart()}\n`);
    local = await makeTestFile(sizeMB);

    console.log('[1/2] single-stream upload (plain STOR, one connection)');
    const plain = await ff.uploadFile(local, remoteStream, { multipart: false, onProgress: progressPrinter() });
    console.log(`\n      done in ${(plain.durationMs / 1000).toFixed(1)} s  (${plain.throughputMBps.toFixed(2)} MB/s)\n`);

    console.log(`[2/2] multipart upload (${config.partSizeMiB} MiB parts, up to ${config.uploadConcurrency} parallel connections)`);
    const multi = await ff.uploadFile(local, remoteMulti, { onProgress: progressPrinter() });
    console.log(
      `\n      done in ${(multi.durationMs / 1000).toFixed(1)} s  (${multi.throughputMBps.toFixed(2)} MB/s), mode=${multi.mode}, ${multi.parts} parts\n`,
    );

    console.log('---------------------------------------------------------------');
    console.log(`single-stream : ${(plain.durationMs / 1000).toFixed(1).padStart(8)} s  ${plain.throughputMBps.toFixed(2).padStart(8)} MB/s`);
    console.log(`multipart     : ${(multi.durationMs / 1000).toFixed(1).padStart(8)} s  ${multi.throughputMBps.toFixed(2).padStart(8)} MB/s`);
    if (multi.mode !== 'multipart') {
      console.log('the server did not use multipart, so there is nothing to compare');
      return;
    }
    const saved = plain.durationMs - multi.durationMs;
    if (saved > 0 && multi.durationMs > 0) {
      console.log(
        `multipart was ${(plain.durationMs / multi.durationMs).toFixed(2)}x faster: saved ${(saved / 1000).toFixed(1)} s (${((100 * saved) / plain.durationMs).toFixed(0)}% less time)`,
      );
    } else {
      console.log(`multipart was not faster this time (${(-saved / 1000).toFixed(1)} s slower)`);
    }
  } finally {
    for (const r of [remoteStream, remoteMulti]) await ff.delete(r).catch(() => undefined);
    await ff.close();
    if (local) fs.rmSync(path.dirname(local), { recursive: true, force: true });
  }
}

main().catch((e: unknown) => {
  console.error('\nerror:', e instanceof Error ? e.message : e);
  process.exit(1);
});
