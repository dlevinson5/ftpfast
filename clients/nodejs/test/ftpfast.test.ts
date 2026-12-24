import { test } from 'node:test';
import * as assert from 'node:assert/strict';
import * as fs from 'fs';
import * as os from 'os';
import * as path from 'path';
import { randomBytes } from 'crypto';
import {
  AbortedError,
  AuthenticationError,
  ConfigError,
  FTPFast,
  FTPFastConfig,
  FTPFastError,
  NoUploadError,
  NotFoundError,
  ReplyError,
  defaultConfig,
} from '../src';
import { parseListLine, planParts, Tracker } from '../src/util';
import { replyError } from '../src/errors';
import { resolveConfig } from '../src/config';
import { parseFeat } from '../src/session';

// ---------------------------------------------------------------- unit tests

test('defaultConfig matches the specification', () => {
  const c = defaultConfig();
  assert.deepEqual(
    { ...c },
    {
      host: '127.0.0.1',
      port: 2121,
      username: '',
      password: '',
      tls: true,
      tlsMinVersion: '1.2',
      insecureSkipVerify: false,
      partSizeMiB: 16,
      uploadConcurrency: 16,
      downloadConcurrency: 16,
      disableMultipart: false,
      useXmpExtensions: true,
      timeoutMs: 30000,
    },
  );
});

test('resolveConfig fills defaults, clamps and validates', () => {
  const z = resolveConfig({});
  assert.equal(z.host, '127.0.0.1');
  assert.equal(z.port, 2121);
  assert.equal(z.partSizeMiB, 16);
  assert.equal(resolveConfig({ partSizeMiB: 1 }).partSizeMiB, 5);
  assert.equal(resolveConfig({ partSizeMiB: 99999 }).partSizeMiB, 5120);
  assert.equal(resolveConfig({ partSizeMiB: 0 }).partSizeMiB, 16);
  assert.equal(resolveConfig({ uploadConcurrency: -3 }).uploadConcurrency, 16);
  assert.equal(resolveConfig({ timeoutMs: 0 }).timeoutMs, 30000);
  assert.equal(resolveConfig({ tls: false }).tls, false);
  assert.throws(() => resolveConfig({ port: 70000 }), ConfigError);
  assert.throws(() => resolveConfig({ tlsMinVersion: '1.0' as '1.2' }), ConfigError);
  assert.throws(() => resolveConfig({ passwordFile: '/nonexistent/pw' }), ConfigError);
  assert.throws(() => new FTPFast({ port: 0.5 }), FTPFastError);
});

test('password sources: explicit > file > environment', () => {
  const pw = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'ff-')), 'pw');
  fs.writeFileSync(pw, 'from-file\n');
  const saved = process.env.FTPFAST_PASSWORD;
  try {
    delete process.env.FTPFAST_PASSWORD;
    assert.equal(resolveConfig({ passwordFile: pw }).password, 'from-file');
    process.env.FTPFAST_PASSWORD = 'from-env';
    assert.equal(resolveConfig({}).password, 'from-env');
    assert.equal(resolveConfig({ password: 'explicit', passwordFile: pw }).password, 'explicit');
  } finally {
    if (saved === undefined) delete process.env.FTPFAST_PASSWORD;
    else process.env.FTPFAST_PASSWORD = saved;
  }
});

test('error categories', () => {
  const e = replyError(550, '550 No such file');
  assert.ok(e instanceof NotFoundError && e instanceof ReplyError && e instanceof FTPFastError);
  assert.equal(e.code, 550);
  assert.equal(e.replyMessage, 'No such file');
  assert.ok(!(replyError(530, '530 no') instanceof NotFoundError));
  assert.ok(new AbortedError() instanceof FTPFastError);
});

test('planParts', () => {
  assert.deepEqual(planParts(0, 10), []);
  assert.deepEqual(planParts(25, 10), [
    { number: 1, offset: 0, size: 10 },
    { number: 2, offset: 10, size: 10 },
    { number: 3, offset: 20, size: 5 },
  ]);
  assert.equal(planParts(20, 10).length, 2);
});

test('parseListLine', () => {
  const now = new Date(Date.UTC(2026, 11, 23, 12, 0));
  const f = parseListLine('-rw-r--r-- 1 ftp ftp      1048576 Dec 19 23:00 my file.bin', now);
  assert.equal(f.name, 'my file.bin');
  assert.equal(f.size, 1048576);
  assert.equal(f.isDirectory, false);
  assert.equal(f.permissions, '-rw-r--r--');
  assert.equal(f.modifiedTime?.toISOString(), '2026-12-19T23:00:00.000Z');
  const d = parseListLine('drwxr-xr-x 1 ftp ftp            0 Jan  2  2024 sub', now);
  assert.ok(d.isDirectory);
  assert.equal(d.name, 'sub');
  assert.equal(d.modifiedTime?.getUTCFullYear(), 2024);
  assert.equal(parseListLine('-rw-r--r-- 1 ftp ftp 1 Dec 30 10:00 old', now).modifiedTime?.getUTCFullYear(), 2025);
  const l = parseListLine('lrwxrwxrwx 1 ftp ftp 4 Dec 19 23:00 link -> target', now);
  assert.ok(l.isSymlink);
  assert.equal(l.name, 'link');
  const bad = parseListLine('garbage line', now);
  assert.equal(bad.name, 'garbage line');
  assert.equal(bad.size, 0);
});

test('parseFeat', () => {
  const m = parseFeat('211-Features:\n X-MP INIT;PART\n REST STREAM\n UTF8\n211 End');
  assert.equal(m.get('X-MP'), 'INIT;PART');
  assert.equal(m.get('REST'), 'STREAM');
  assert.equal(m.get('UTF8'), '');
});

test('Tracker is monotonic and emits the final callback exactly once', () => {
  const calls: number[] = [];
  const t = new Tracker((d) => calls.push(d), 10);
  t.add(4);
  t.add(6);
  t.finish();
  assert.deepEqual(calls, [4, 10]);
  const z: number[] = [];
  new Tracker((d, tot) => z.push(d + tot), 0).finish();
  assert.equal(z.length, 1);
});

test('connect failure is an FTPFastError', async () => {
  const ff = new FTPFast({ port: 1, timeoutMs: 2000 });
  await assert.rejects(ff.connect(), FTPFastError);
  await ff.close();
});

// ---------------------------------------------------------------- integration tests

function integrationConfig(): FTPFastConfig | undefined {
  const host = process.env.FTPFAST_TEST_HOST;
  if (!host) return undefined;
  return {
    host,
    port: Number(process.env.FTPFAST_TEST_PORT ?? 2121),
    username: process.env.FTPFAST_TEST_USER ?? 'test',
    password: process.env.FTPFAST_TEST_PASSWORD ?? 'password',
    insecureSkipVerify: process.env.FTPFAST_TEST_INSECURE === '1',
    partSizeMiB: 5,
    uploadConcurrency: 4,
    downloadConcurrency: 4,
  };
}

const cfg = integrationConfig();
const skip = cfg ? false : 'set FTPFAST_TEST_HOST (and optionally _PORT, _USER, _PASSWORD, _INSECURE) to run integration tests';
const uniq = (): string => Date.now().toString(36) + Math.random().toString(36).slice(2, 6);

test('integration: control operations', { skip }, async () => {
  const ff = new FTPFast(cfg);
  const dir = `/sdk-ts-ctl-${uniq()}`;
  try {
    await ff.connect();
    assert.ok(ff.isConnected());
    assert.equal(await ff.supportsMultipart(), true);
    assert.ok('X-MP' in (await ff.features()));
    await ff.noop();
    await ff.mkdirAll(`${dir}/a/b`);
    await ff.mkdirAll(`${dir}/a/b`); // existing directories are tolerated
    assert.equal(await ff.exists(`${dir}/a`), true);
    assert.equal(await ff.exists(`${dir}/nope`), false);

    const data = Buffer.from('hello ftpfast');
    await ff.uploadBytes(data, `${dir}/a/hello one.txt`);
    const entries = await ff.list(`${dir}/a`);
    const byName = new Map(entries.map((e) => [e.name, e]));
    assert.equal(byName.get('hello one.txt')?.size, data.length);
    assert.equal(byName.get('b')?.isDirectory, true);
    assert.equal((await ff.listNames(`${dir}/a`)).length, 2);
    assert.equal(await ff.size(`${dir}/a/hello one.txt`), data.length);
    const mt = await ff.modifiedTime(`${dir}/a/hello one.txt`);
    assert.ok(Date.now() - mt.getTime() < 24 * 3600 * 1000);
    await ff.rename(`${dir}/a/hello one.txt`, `${dir}/a/two.txt`);
    const dl = await ff.downloadBytes(`${dir}/a/two.txt`);
    assert.ok(dl.data.equals(data));
    assert.equal(dl.result.mode, 'stream');
    await ff.cwd(`${dir}/a`);
    assert.equal(await ff.pwd(), `${dir}/a`);
    await ff.cdup();
    await ff.delete(`${dir}/a/two.txt`);
    await assert.rejects(ff.size(`${dir}/a/two.txt`), NotFoundError);
    for (const d of [`${dir}/a/b`, `${dir}/a`, dir]) await ff.rmdir(d);
    await assert.rejects(ff.multipartAbort(`${dir}/none`), NoUploadError);
    assert.equal(await ff.multipartStatus(`${dir}/none`), null);
  } finally {
    await ff.close();
  }
  assert.equal(ff.isConnected(), false);
});

test('integration: multipart, range and stream transfers', { skip }, async () => {
  const ff = new FTPFast(cfg);
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'ff-ts-'));
  const data = randomBytes(12 * 1024 * 1024 + 123); // 3 parts of 5 MiB
  const local = path.join(tmp, 'src.bin');
  fs.writeFileSync(local, data);
  const remote = `/sdk-ts-xfer-${uniq()}.bin`;
  try {
    let last = 0;
    const res = await ff.uploadFile(local, remote, {
      onProgress: (d, total) => {
        assert.ok(d >= last, 'progress must not go backwards');
        assert.equal(total, data.length);
        last = d;
      },
    });
    assert.equal(res.mode, 'multipart');
    assert.equal(res.parts, 3);
    assert.equal(res.bytesTransferred, data.length);
    assert.ok(res.uploadId.length > 0);
    assert.equal(last, data.length);
    assert.equal(await ff.size(remote), data.length);

    const dl = path.join(tmp, 'nested', 'dl.bin');
    const dres = await ff.downloadFile(remote, dl);
    assert.equal(dres.mode, 'range');
    assert.equal(dres.parts, 3);
    assert.ok(fs.readFileSync(dl).equals(data));
    assert.equal(fs.existsSync(dl + '.ftpfast.part'), false);

    const remote2 = remote + '.single';
    const sres = await ff.uploadFile(local, remote2, { multipart: false });
    assert.equal(sres.mode, 'stream');
    assert.equal(sres.parts, 1);
    const dl2 = path.join(tmp, 'dl2.bin');
    assert.equal((await ff.downloadFile(remote2, dl2, { multipart: false })).mode, 'stream');
    assert.ok(fs.readFileSync(dl2).equals(data));

    const empty = remote + '.empty';
    await ff.uploadBytes(new Uint8Array(0), empty);
    assert.equal(await ff.size(empty), 0);

    await assert.rejects(ff.downloadFile('/does-not-exist.bin', path.join(tmp, 'x.bin')), NotFoundError);
    for (const r of [remote, remote2, empty]) await ff.delete(r);
  } finally {
    await ff.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('integration: resume and abort', { skip }, async () => {
  const ff = new FTPFast(cfg);
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'ff-ts-'));
  const data = randomBytes(11 * 1024 * 1024); // 3 parts of 5 MiB
  const local = path.join(tmp, 'r.bin');
  fs.writeFileSync(local, data);
  const remote = `/sdk-ts-resume-${uniq()}.bin`;
  const partMiB = 5 * 1024 * 1024;
  try {
    // Seed the server with only part 2, using the SDK's own protocol layer.
    const { Session } = await import('../src/session');
    const { Readable } = await import('stream');
    const { createHash } = await import('crypto');
    const s = await Session.open(ff.config);
    const init = await s.mpInit(partMiB, data.length, remote);
    const part2 = data.subarray(partMiB, 2 * partMiB);
    await s.mpPartStor(init.uploadId, 2, part2.length, createHash('sha256').update(part2).digest('hex'), remote, Readable.from([part2]));
    await s.close();

    const st = await ff.multipartStatus(remote);
    assert.equal(st?.uploadId, init.uploadId);
    assert.deepEqual(st?.completedParts, [2]);

    let progressed = 0;
    const res = await ff.resumeUpload(local, remote, { onProgress: (d) => (progressed = d) });
    assert.equal(res.uploadId, init.uploadId);
    assert.equal(res.mode, 'multipart');
    assert.equal(progressed, data.length);
    const dl = path.join(tmp, 'r.dl');
    await ff.downloadFile(remote, dl);
    assert.ok(fs.readFileSync(dl).equals(data));
    await ff.delete(remote);

    // A second in-flight upload that we abort.
    const remote3 = remote + '.abort';
    const s2 = await Session.open(ff.config);
    const init3 = await s2.mpInit(partMiB, data.length, remote3);
    await s2.close();
    assert.equal(await ff.multipartAbort(remote3), init3.uploadId);
    assert.equal(await ff.multipartStatus(remote3), null);
  } finally {
    await ff.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test('integration: wrong password', { skip }, async () => {
  const ff = new FTPFast({ ...cfg, password: 'definitely-wrong' });
  await assert.rejects(ff.connect(), AuthenticationError);
  await ff.close();
});

test('integration: cancellation', { skip }, async () => {
  const ff = new FTPFast(cfg);
  const ctl = new AbortController();
  ctl.abort();
  await assert.rejects(ff.uploadBytes(Buffer.from('x'), '/sdk-ts-cancel.txt', { signal: ctl.signal }), AbortedError);

  // Abort in the middle of a multipart upload.
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'ff-ts-'));
  const local = path.join(tmp, 'big.bin');
  fs.writeFileSync(local, randomBytes(30 * 1024 * 1024));
  const ctl2 = new AbortController();
  const remote = `/sdk-ts-cancel-${uniq()}.bin`;
  try {
    const p = ff.uploadFile(local, remote, { signal: ctl2.signal, onProgress: () => ctl2.abort() });
    await assert.rejects(p, AbortedError);
  } finally {
    await ff.multipartAbort(remote).catch(() => undefined);
    await ff.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});
