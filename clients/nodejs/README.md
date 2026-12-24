# ftpfast Node.js (TypeScript) client

Published to the GitHub Packages npm registry. Point the `@dlevinson5` scope at it (in `.npmrc`) and authenticate with a
personal access token that has `read:packages` (see [Installing from GitHub](../README.md#installing-from-github)):

```sh
echo "@dlevinson5:registry=https://npm.pkg.github.com" >> .npmrc
echo "//npm.pkg.github.com/:_authToken=\${GITHUB_TOKEN}" >> .npmrc
npm install @dlevinson5/ftpfast       # or: npm install ../path/to/ftpfast/clients/nodejs
```

Requires Node.js 18+. No runtime dependencies (built-in `net`, `tls`, `fs`, `crypto` only). Type declarations and
TSDoc comments ship with the package, so editors show documentation for every method and option. The language
independent contract is in [docs/CLIENT_API_SPEC.md](../../docs/CLIENT_API_SPEC.md).

```ts
import { FTPFast } from '@dlevinson5/ftpfast';

const ff = new FTPFast({
  host: 'files.example.com',
  username: 'alice',
  password: 'secret',
  onProgress: (done, total) => process.stdout.write(`\r${done} / ${total}`),
});

try {
  const res = await ff.uploadFile('./master.mov', '/ingest/master.mov');
  console.log(`\n${res.mode}: ${res.parts} parts, ${res.throughputMBps.toFixed(1)} MB/s`);

  for (const e of await ff.list('/ingest')) console.log(e.name, e.size);
  await ff.downloadFile('/ingest/master.mov', './copy.mov');
} finally {
  await ff.close();
}
```

Notes:

- Every `FTPFastConfig` property is optional; see `defaultConfig()` for the defaults.
- Transfers accept `{ multipart?: boolean, onProgress?, signal? }`. Pass an `AbortSignal` to cancel; the promise then
  rejects with `AbortedError`. Control operations (`list`, `mkdir`, ...) are bounded by `timeoutMs`.
- All errors extend `FTPFastError`: `ConfigError`, `AuthenticationError`, `TlsError`, `ReplyError` (and its subtype
  `NotFoundError` for `550`), `NoUploadError`, `UnsupportedError`, `AbortedError`.
- `resumeUpload` re-uses parts that the server already holds (verified by SHA-256) after an interrupted upload.

## Build and test

```sh
npm install
npm run build                 # tsc -> dist/
npm test                      # unit tests (+ integration tests when FTPFAST_TEST_HOST is set)
FTPFAST_TEST_HOST=127.0.0.1 FTPFAST_TEST_PORT=2121 FTPFAST_TEST_INSECURE=1 npm test
```
