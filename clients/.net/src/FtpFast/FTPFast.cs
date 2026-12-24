#nullable enable
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.IO;
using System.Threading;
using System.Threading.Tasks;

namespace FtpFast
{
    /// <summary>
    /// The ftpfast client controller. It supports all standard FTP/FTPS operations and the multipart delivery verbs
    /// (<c>SITE MPINIT</c>, <c>MPPART</c>, <c>MPCOMPLETE</c>, <c>MPSTATUS</c>, <c>MPABORT</c>).
    /// </summary>
    /// <remarks>
    /// The controller owns one control session for standard commands; control operations are serialised internally.
    /// Transfer methods (<see cref="UploadFileAsync"/>, <see cref="DownloadFileAsync"/>, <see cref="ResumeUploadAsync"/>, ...)
    /// open their own sessions and may run concurrently with each other. Cancellation is reported with
    /// <see cref="OperationCanceledException"/>; every other failure derives from <see cref="FTPFastException"/>.
    /// </remarks>
    /// <example>
    /// <code>
    /// var config = new FTPFastConfig { Host = "files.example.com", Username = "alice", Password = "secret" };
    /// await using var ff = new FTPFast(config);
    /// var result = await ff.UploadFileAsync("./master.mov", "/ingest/master.mov");
    /// Console.WriteLine($"{result.Mode}: {result.Parts} parts in {result.DurationMs} ms");
    /// </code>
    /// </example>
    public sealed class FTPFast : IAsyncDisposable, IDisposable
    {
        private const int RetryAttempts = 3;

        private readonly FTPFastConfig cfg;
        private readonly SemaphoreSlim controlLock = new SemaphoreSlim(1, 1);
        private FtpSession? ctl;

        /// <summary>
        /// Validates the configuration and applies defaults. No network connection is made until the first operation
        /// (or <see cref="ConnectAsync"/>).
        /// </summary>
        /// <param name="config">The configuration; <c>null</c> selects the defaults. It is copied.</param>
        /// <exception cref="FTPFastConfigException">The configuration is invalid.</exception>
        public FTPFast(FTPFastConfig? config = null)
        {
            cfg = (config ?? FTPFastConfig.Default()).Resolve();
        }

        /// <summary>The effective (validated and normalised) configuration. It includes the password; do not log it.</summary>
        public FTPFastConfig Config => cfg;

        // ------------------------------------------------------------------ control session

        private async Task<T> WithControlAsync<T>(Func<FtpSession, Task<T>> fn, CancellationToken ct)
        {
            try
            {
                await controlLock.WaitAsync(ct).ConfigureAwait(false);
                try
                {
                    if (ctl == null || ctl.Broken)
                    {
                        ctl?.Dispose();
                        ctl = await FtpSession.OpenAsync(cfg, ct).ConfigureAwait(false);
                    }
                    var s = ctl;
                    try
                    {
                        using (ct.Register(s.Dispose)) return await fn(s).ConfigureAwait(false);
                    }
                    finally
                    {
                        if (s.Broken)
                        {
                            s.Dispose();
                            if (ReferenceEquals(ctl, s)) ctl = null;
                        }
                    }
                }
                finally
                {
                    controlLock.Release();
                }
            }
            catch (Exception e)
            {
                var n = Errors.Normalize(e, ct);
                if (ReferenceEquals(n, e)) throw;
                throw n;
            }
        }

        private Task WithControlAsync(Func<FtpSession, Task> fn, CancellationToken ct) =>
            WithControlAsync<bool>(async s =>
            {
                await fn(s).ConfigureAwait(false);
                return true;
            }, ct);

        /// <summary>Opens and authenticates the control session. Optional: every operation connects on demand.</summary>
        public Task ConnectAsync(CancellationToken ct = default) => WithControlAsync(s => Task.CompletedTask, ct);

        /// <summary>
        /// Sends <c>QUIT</c> (best effort) and releases the control session. Idempotent; the controller can be reused
        /// afterwards (it reconnects lazily).
        /// </summary>
        public async Task CloseAsync()
        {
            await controlLock.WaitAsync().ConfigureAwait(false);
            try
            {
                var s = ctl;
                ctl = null;
                if (s != null) await s.CloseAsync().ConfigureAwait(false);
            }
            finally
            {
                controlLock.Release();
            }
        }

        /// <summary>Whether a control session is currently open.</summary>
        public bool IsConnected => ctl != null && !ctl.Broken;

        /// <summary>The parsed <c>FEAT</c> response (upper-cased feature name to its arguments).</summary>
        public Task<IReadOnlyDictionary<string, string>> FeaturesAsync(CancellationToken ct = default) =>
            WithControlAsync<IReadOnlyDictionary<string, string>>(s =>
                Task.FromResult<IReadOnlyDictionary<string, string>>(new Dictionary<string, string>(s.Feats)), ct);

        /// <summary>Whether the server advertised the <c>X-MP</c> multipart extension.</summary>
        public Task<bool> SupportsMultipartAsync(CancellationToken ct = default) =>
            WithControlAsync(s => Task.FromResult(s.HasXmp), ct);

        /// <summary>Sends <c>NOOP</c>, verifying the control connection and keeping it alive.</summary>
        public Task NoopAsync(CancellationToken ct = default) => WithControlAsync(s => s.ExpectAsync(new[] { 200 }, "NOOP"), ct);

        // ------------------------------------------------------------------ standard FTP operations

        /// <summary>Returns the current working directory (<c>PWD</c>).</summary>
        public Task<string> PwdAsync(CancellationToken ct = default) => WithControlAsync(s => s.PwdAsync(), ct);

        /// <summary>Changes the working directory (<c>CWD</c>).</summary>
        public Task CwdAsync(string path, CancellationToken ct = default) =>
            WithControlAsync(s => s.ExpectAsync(new[] { 250 }, "CWD " + path), ct);

        /// <summary>Changes to the parent directory (<c>CDUP</c>).</summary>
        public Task CdupAsync(CancellationToken ct = default) => WithControlAsync(s => s.ExpectAsync(new[] { 250 }, "CDUP"), ct);

        /// <summary>Returns the parsed <c>LIST</c> entries of <paramref name="path"/> (the working directory when empty).</summary>
        public Task<IReadOnlyList<FileEntry>> ListAsync(string path = "", CancellationToken ct = default) =>
            WithControlAsync<IReadOnlyList<FileEntry>>(async s =>
            {
                var now = DateTime.UtcNow;
                var entries = new List<FileEntry>();
                foreach (var line in await s.ListingAsync("LIST", path, ct).ConfigureAwait(false)) entries.Add(Util.ParseListLine(line, now));
                return entries;
            }, ct);

        /// <summary>Returns the bare names of the entries of <paramref name="path"/> (<c>NLST</c>).</summary>
        public Task<IReadOnlyList<string>> ListNamesAsync(string path = "", CancellationToken ct = default) =>
            WithControlAsync<IReadOnlyList<string>>(async s => await s.ListingAsync("NLST", path, ct).ConfigureAwait(false), ct);

        /// <summary>Creates a single directory (<c>MKD</c>).</summary>
        public Task MkdirAsync(string path, CancellationToken ct = default) =>
            WithControlAsync(s => s.ExpectAsync(new[] { 257 }, "MKD " + path), ct);

        /// <summary>Creates <paramref name="path"/> and any missing parents; existing directories are tolerated.</summary>
        public Task MkdirAllAsync(string path, CancellationToken ct = default) => WithControlAsync(s => s.MkdirAllAsync(path), ct);

        /// <summary>Removes an empty directory (<c>RMD</c>).</summary>
        public Task RmdirAsync(string path, CancellationToken ct = default) =>
            WithControlAsync(s => s.ExpectAsync(new[] { 250 }, "RMD " + path), ct);

        /// <summary>Removes a file (<c>DELE</c>).</summary>
        public Task DeleteAsync(string path, CancellationToken ct = default) =>
            WithControlAsync(s => s.ExpectAsync(new[] { 250 }, "DELE " + path), ct);

        /// <summary>Moves a remote file or directory (<c>RNFR</c> + <c>RNTO</c>).</summary>
        public Task RenameAsync(string from, string to, CancellationToken ct = default) =>
            WithControlAsync(async s =>
            {
                await s.ExpectAsync(new[] { 350 }, "RNFR " + from).ConfigureAwait(false);
                await s.ExpectAsync(new[] { 250 }, "RNTO " + to).ConfigureAwait(false);
            }, ct);

        /// <summary>Returns the size in bytes of a remote file (<c>SIZE</c>).</summary>
        public Task<long> SizeAsync(string path, CancellationToken ct = default) => WithControlAsync(s => s.SizeAsync(path), ct);

        /// <summary>Returns the modification time (UTC) of a remote file (<c>MDTM</c>).</summary>
        public Task<DateTime> ModifiedTimeAsync(string path, CancellationToken ct = default) => WithControlAsync(s => s.MdtmAsync(path), ct);

        /// <summary>Whether <paramref name="path"/> is an existing remote file or directory.</summary>
        public Task<bool> ExistsAsync(string path, CancellationToken ct = default) =>
            WithControlAsync(async s =>
            {
                try
                {
                    await s.SizeAsync(path).ConfigureAwait(false);
                    return true;
                }
                catch (FTPFastReplyException)
                {
                    // not a file; try a directory
                }
                var wd = await s.PwdAsync().ConfigureAwait(false);
                try
                {
                    await s.ExpectAsync(new[] { 250 }, "CWD " + path).ConfigureAwait(false);
                }
                catch (FTPFastReplyException)
                {
                    return false;
                }
                await s.ExpectAsync(new[] { 250 }, "CWD " + wd).ConfigureAwait(false);
                return true;
            }, ct);

        // ------------------------------------------------------------------ multipart status / abort

        /// <summary>
        /// Returns the server's view of the in-flight multipart upload for <paramref name="remotePath"/>
        /// (<c>SITE MPSTATUS</c>), or <c>null</c> when there is none or the server does not support multipart.
        /// </summary>
        public Task<MultipartStatus?> MultipartStatusAsync(string remotePath, CancellationToken ct = default) =>
            WithControlAsync(s => s.HasXmp ? s.MpStatusAsync(remotePath) : Task.FromResult<MultipartStatus?>(null), ct);

        /// <summary>
        /// Aborts the in-flight multipart upload for <paramref name="remotePath"/> (<c>SITE MPABORT</c>) and returns its upload id.
        /// </summary>
        /// <exception cref="FTPFastNoUploadException">Nothing is in flight.</exception>
        /// <exception cref="FTPFastUnsupportedException">The server lacks the <c>X-MP</c> extension.</exception>
        public Task<string> MultipartAbortAsync(string remotePath, CancellationToken ct = default) =>
            WithControlAsync(s =>
            {
                if (!s.HasXmp) throw new FTPFastUnsupportedException("the server does not advertise the X-MP multipart extension");
                return s.MpAbortAsync(remotePath);
            }, ct);

        // ------------------------------------------------------------------ transfers

        private bool MultipartAllowed(TransferOptions? opts, bool upload)
        {
            if (cfg.DisableMultipart) return false;
            if (opts?.Multipart == false) return false;
            return !upload || cfg.UseXmpExtensions;
        }

        private Tracker NewTracker(TransferOptions? opts, long total) => new Tracker(opts?.OnProgress ?? cfg.OnProgress, total);

        private static async Task<T> GuardAsync<T>(CancellationToken ct, Func<Task<T>> fn)
        {
            try
            {
                ct.ThrowIfCancellationRequested();
                return await fn().ConfigureAwait(false);
            }
            catch (Exception e)
            {
                var n = Errors.Normalize(e, ct);
                if (ReferenceEquals(n, e)) throw;
                throw n;
            }
        }

        /// <summary>
        /// Uploads a local file to <paramref name="remotePath"/>. Uses parallel multipart parts
        /// (<c>SITE MPINIT</c>/<c>MPPART</c>/<c>MPCOMPLETE</c>) when the configuration, the options and the server allow it,
        /// and a plain single-stream <c>STOR</c> otherwise. If a multipart upload fails it is left on the server so that
        /// <see cref="ResumeUploadAsync"/> can continue it; use <see cref="MultipartAbortAsync"/> to discard it.
        /// </summary>
        public Task<TransferResult> UploadFileAsync(string localPath, string remotePath, TransferOptions? options = null, CancellationToken ct = default) =>
            GuardAsync(ct, () => UploadCoreAsync(new FileSource(localPath), localPath, remotePath, options, ct));

        /// <summary>Uploads an in-memory buffer to <paramref name="remotePath"/>, with the same multipart rules as <see cref="UploadFileAsync"/>.</summary>
        public Task<TransferResult> UploadBytesAsync(byte[] data, string remotePath, TransferOptions? options = null, CancellationToken ct = default) =>
            GuardAsync(ct, () => UploadCoreAsync(new BufferSource(data), "", remotePath, options, ct));

        private async Task<TransferResult> UploadCoreAsync(ISource src, string localPath, string remotePath, TransferOptions? opts, CancellationToken ct)
        {
            var sw = Stopwatch.StartNew();
            long total = src.Length;
            var prog = NewTracker(opts, total);
            string uploadId;
            long partSize;
            var primary = await FtpSession.OpenAsync(cfg, ct).ConfigureAwait(false);
            try
            {
                if (!MultipartAllowed(opts, true) || !primary.HasXmp)
                {
                    using (var rs = src.Open(0, total))
                        await primary.StorAsync(remotePath, 0, rs, n => prog.Add(n), ct).ConfigureAwait(false);
                    prog.Finish();
                    return Util.MakeResult("upload", localPath, remotePath, "", "stream", total, 1, sw);
                }
                // MPINIT on a dedicated session that is then closed: an idle control session would hit the server idle timeout.
                (uploadId, partSize) = await primary.MpInitAsync(cfg.PartSizeBytes, total, remotePath).ConfigureAwait(false);
            }
            finally
            {
                await primary.CloseAsync().ConfigureAwait(false);
            }
            var parts = Util.PlanParts(total, partSize);
            await UploadPartsAsync(src, uploadId, remotePath, parts, prog, ct).ConfigureAwait(false);
            await CompleteUploadAsync(uploadId, ct).ConfigureAwait(false);
            prog.Finish();
            return Util.MakeResult("upload", localPath, remotePath, uploadId, "multipart", total, parts.Count, sw);
        }

        private sealed class UploadWorker : Worker<PartSpec>
        {
            private readonly FTPFast owner;
            private readonly ISource src;
            private readonly string uploadId;
            private readonly string remotePath;
            private readonly Tracker prog;
            private FtpSession? session;

            internal UploadWorker(FTPFast owner, ISource src, string uploadId, string remotePath, Tracker prog)
            {
                this.owner = owner;
                this.src = src;
                this.uploadId = uploadId;
                this.remotePath = remotePath;
                this.prog = prog;
            }

            internal override async Task RunAsync(PartSpec p, CancellationToken ct)
            {
                var (hex, bytes) = await Util.Sha256RangeAsync(src, p.Offset, p.Size, ct).ConfigureAwait(false);
                if (bytes != p.Size) throw new FTPFastException($"source changed size: part {p.Number} read {bytes} of {p.Size} bytes");
                Exception? last = null;
                for (int attempt = 0; attempt < RetryAttempts; attempt++)
                {
                    ct.ThrowIfCancellationRequested();
                    try
                    {
                        session ??= await FtpSession.OpenAsync(owner.cfg, ct).ConfigureAwait(false);
                        using (var s = src.Open(p.Offset, p.Size))
                            await session.MpPartStorAsync(uploadId, p.Number, p.Size, hex, remotePath, s, ct).ConfigureAwait(false);
                        prog.Add(p.Size);
                        return;
                    }
                    catch (Exception e)
                    {
                        last = e;
                        session?.Dispose();
                        session = null;
                        if (ct.IsCancellationRequested || Errors.IsPermanent(e)) throw;
                        await Util.BackoffAsync(attempt, ct).ConfigureAwait(false);
                    }
                }
                throw new FTPFastException($"part {p.Number} failed after {RetryAttempts} attempts: {last?.Message}", last);
            }

            internal override async Task CloseAsync()
            {
                if (session != null) await session.CloseAsync().ConfigureAwait(false);
            }
        }

        private Task UploadPartsAsync(ISource src, string uploadId, string remotePath, List<PartSpec> todo, Tracker prog, CancellationToken ct) =>
            WorkerPool.RunAsync(todo, cfg.UploadConcurrency, ct, () => new UploadWorker(this, src, uploadId, remotePath, prog));

        private async Task CompleteUploadAsync(string uploadId, CancellationToken ct)
        {
            Exception? err = null;
            for (int attempt = 0; attempt < RetryAttempts; attempt++)
            {
                FtpSession? s = null;
                try
                {
                    s = await FtpSession.OpenAsync(cfg, ct).ConfigureAwait(false);
                    await s.MpCompleteAsync(uploadId).ConfigureAwait(false);
                    return;
                }
                catch (Exception e)
                {
                    err = e;
                    if (Errors.IsPermanent(e) || e is FTPFastNotFoundException || ct.IsCancellationRequested) break;
                    await Util.BackoffAsync(attempt, ct).ConfigureAwait(false);
                }
                finally
                {
                    if (s != null) await s.CloseAsync().ConfigureAwait(false);
                }
            }
            System.Runtime.ExceptionServices.ExceptionDispatchInfo.Capture(err!).Throw();
        }

        /// <summary>
        /// Continues an interrupted multipart upload of <paramref name="localPath"/> to <paramref name="remotePath"/>. It asks the
        /// server which parts it already holds (<c>SITE MPSTATUS</c>), re-verifies them against the local bytes by SHA-256,
        /// uploads only the missing or changed parts and commits with <c>SITE MPCOMPLETE</c>. If no matching upload is in
        /// flight a fresh upload is started. Without multipart support it continues a plain upload with <c>REST</c> when the
        /// server allows it.
        /// </summary>
        public Task<TransferResult> ResumeUploadAsync(string localPath, string remotePath, TransferOptions? options = null, CancellationToken ct = default) =>
            GuardAsync(ct, async () =>
            {
                var sw = Stopwatch.StartNew();
                var src = new FileSource(localPath);
                long total = src.Length;
                MultipartStatus? rep;
                var primary = await FtpSession.OpenAsync(cfg, ct).ConfigureAwait(false);
                try
                {
                    if (!MultipartAllowed(options, true) || !primary.HasXmp)
                    {
                        long restOff = 0;
                        if (primary.HasRestStream)
                        {
                            try
                            {
                                long rs = await primary.SizeAsync(remotePath).ConfigureAwait(false);
                                if (rs > 0 && rs <= total) restOff = rs;
                            }
                            catch (FTPFastReplyException)
                            {
                                // start from the beginning
                            }
                        }
                        var p0 = NewTracker(options, total);
                        p0.Add(restOff);
                        if (restOff < total)
                        {
                            using var rs2 = src.Open(restOff, total - restOff);
                            await primary.StorAsync(remotePath, restOff, rs2, n => p0.Add(n), ct).ConfigureAwait(false);
                        }
                        p0.Finish();
                        return Util.MakeResult("upload", localPath, remotePath, "", "stream", total, 1, sw);
                    }
                    rep = await primary.MpStatusAsync(remotePath).ConfigureAwait(false);
                }
                finally
                {
                    await primary.CloseAsync().ConfigureAwait(false);
                }
                if (rep == null || rep.PartSize <= 0 || rep.TotalSize != total)
                    return await UploadCoreAsync(src, localPath, remotePath, options, ct).ConfigureAwait(false);

                var have = new Dictionary<int, string>();
                foreach (var p in rep.Parts)
                    if (p.Uploaded) have[p.PartNumber] = p.Digest.StartsWith("sha256:", StringComparison.Ordinal) ? p.Digest.Substring(7) : p.Digest;
                var prog = NewTracker(options, total);
                var parts = Util.PlanParts(total, rep.PartSize);
                var todo = new List<PartSpec>();
                foreach (var p in parts)
                {
                    var (hex, bytes) = await Util.Sha256RangeAsync(src, p.Offset, p.Size, ct).ConfigureAwait(false);
                    if (bytes == p.Size && have.TryGetValue(p.Number, out var d) && d == hex) prog.Add(p.Size);
                    else todo.Add(p);
                }
                await UploadPartsAsync(src, rep.UploadId, remotePath, todo, prog, ct).ConfigureAwait(false);
                await CompleteUploadAsync(rep.UploadId, ct).ConfigureAwait(false);
                prog.Finish();
                return Util.MakeResult("upload", localPath, remotePath, rep.UploadId, "multipart", total, parts.Count, sw);
            });

        /// <summary>
        /// Downloads <paramref name="remotePath"/> to <paramref name="localPath"/>, creating missing parent directories. Uses
        /// parallel <c>REST</c> + <c>RETR</c> ranges when allowed and the server supports <c>REST STREAM</c>, and a single
        /// <c>RETR</c> stream otherwise. The data is written to <c>localPath + ".ftpfast.part"</c> and renamed once complete.
        /// </summary>
        /// <exception cref="FTPFastNotFoundException">The remote file does not exist.</exception>
        public Task<TransferResult> DownloadFileAsync(string remotePath, string localPath, TransferOptions? options = null, CancellationToken ct = default) =>
            GuardAsync(ct, async () =>
            {
                var sw = Stopwatch.StartNew();
                var dir = Path.GetDirectoryName(Path.GetFullPath(localPath));
                if (!string.IsNullOrEmpty(dir)) Directory.CreateDirectory(dir);
                string partPath = localPath + ".ftpfast.part";
                bool multipart = MultipartAllowed(options, false);
                long partSize = cfg.PartSizeBytes;

                long total = -1;
                var primary = await FtpSession.OpenAsync(cfg, ct).ConfigureAwait(false);
                try
                {
                    try
                    {
                        total = await primary.SizeAsync(remotePath).ConfigureAwait(false);
                    }
                    catch (Exception e) when (multipart && (e is FTPFastNotFoundException || Errors.IsPermanent(e)))
                    {
                        throw;
                    }
                    catch (FTPFastException)
                    {
                        // no SIZE: progress total stays unknown
                    }
                    bool parallel = multipart && total > partSize && primary.HasRestStream && cfg.DownloadConcurrency > 1;
                    if (!parallel)
                    {
                        var prog1 = NewTracker(options, total);
                        long n;
                        try
                        {
                            using (var fs = new FileStream(partPath, FileMode.Create, FileAccess.Write, FileShare.None, Util.BufferSize, true))
                            {
                                n = await primary.RetrAsync(remotePath, 0, -1, async (buf, count) =>
                                {
                                    await fs.WriteAsync(buf, 0, count, ct).ConfigureAwait(false);
                                    prog1.Add(count);
                                }, ct).ConfigureAwait(false);
                                await fs.FlushAsync(ct).ConfigureAwait(false);
                            }
                        }
                        catch
                        {
                            TryDelete(partPath);
                            throw;
                        }
                        MoveInto(partPath, localPath);
                        prog1.Finish();
                        return Util.MakeResult("download", localPath, remotePath, "", "stream", n, 1, sw);
                    }
                }
                finally
                {
                    await primary.CloseAsync().ConfigureAwait(false);
                }

                var prog = NewTracker(options, total);
                var parts = Util.PlanParts(total, partSize);
                try
                {
                    using (var fs = new FileStream(partPath, FileMode.Create, FileAccess.Write, FileShare.ReadWrite))
                        fs.SetLength(total);
                    await WorkerPool.RunAsync(parts, cfg.DownloadConcurrency, ct, () => new DownloadWorker(this, remotePath, partPath, total, prog))
                        .ConfigureAwait(false);
                    if (new FileInfo(partPath).Length != total) throw new FTPFastException("downloaded size mismatch for " + remotePath);
                }
                catch
                {
                    TryDelete(partPath);
                    throw;
                }
                MoveInto(partPath, localPath);
                prog.Finish();
                return Util.MakeResult("download", localPath, remotePath, "", "range", total, parts.Count, sw);
            });

        private static void TryDelete(string path)
        {
            try
            {
                File.Delete(path);
            }
            catch (IOException)
            {
                // best effort
            }
        }

        private static void MoveInto(string partPath, string localPath)
        {
            if (File.Exists(localPath)) File.Delete(localPath);
            File.Move(partPath, localPath);
        }

        private sealed class DownloadWorker : Worker<PartSpec>
        {
            private readonly FTPFast owner;
            private readonly string remotePath;
            private readonly string partPath;
            private readonly long total;
            private readonly Tracker prog;
            private FtpSession? session;

            internal DownloadWorker(FTPFast owner, string remotePath, string partPath, long total, Tracker prog)
            {
                this.owner = owner;
                this.remotePath = remotePath;
                this.partPath = partPath;
                this.total = total;
                this.prog = prog;
            }

            internal override async Task RunAsync(PartSpec p, CancellationToken ct)
            {
                long length = p.Offset + p.Size == total ? -1 : p.Size; // final range: read to EOF for a clean 226
                Exception? last = null;
                for (int attempt = 0; attempt < RetryAttempts; attempt++)
                {
                    ct.ThrowIfCancellationRequested();
                    try
                    {
                        session ??= await FtpSession.OpenAsync(owner.cfg, ct).ConfigureAwait(false);
                        long n;
                        using (var fs = new FileStream(partPath, FileMode.Open, FileAccess.Write, FileShare.ReadWrite, Util.BufferSize, true))
                        {
                            fs.Seek(p.Offset, SeekOrigin.Begin);
                            n = await session.RetrAsync(remotePath, p.Offset, length,
                                (buf, count) => fs.WriteAsync(buf, 0, count, ct), ct).ConfigureAwait(false);
                            await fs.FlushAsync(ct).ConfigureAwait(false);
                        }
                        if (n != p.Size) throw new FTPFastException($"range {p.Number}: got {n} of {p.Size} bytes");
                        prog.Add(p.Size);
                        return;
                    }
                    catch (Exception e)
                    {
                        last = e;
                        session?.Dispose();
                        session = null;
                        if (ct.IsCancellationRequested || Errors.IsPermanent(e) || e is FTPFastNotFoundException) throw;
                        await Util.BackoffAsync(attempt, ct).ConfigureAwait(false);
                    }
                }
                throw new FTPFastException($"range {p.Number} failed after {RetryAttempts} attempts: {last?.Message}", last);
            }

            internal override async Task CloseAsync()
            {
                if (session != null) await session.CloseAsync().ConfigureAwait(false);
            }
        }

        /// <summary>Downloads <paramref name="remotePath"/> into memory using a single stream. Intended for small files; use <see cref="DownloadFileAsync"/> for large ones.</summary>
        public Task<(byte[] Data, TransferResult Result)> DownloadBytesAsync(string remotePath, TransferOptions? options = null, CancellationToken ct = default) =>
            GuardAsync(ct, async () =>
            {
                var sw = Stopwatch.StartNew();
                var s = await FtpSession.OpenAsync(cfg, ct).ConfigureAwait(false);
                try
                {
                    long total = -1;
                    try
                    {
                        total = await s.SizeAsync(remotePath).ConfigureAwait(false);
                    }
                    catch (FTPFastReplyException)
                    {
                        // progress total stays unknown
                    }
                    var prog = NewTracker(options, total);
                    using var ms = new MemoryStream();
                    long n = await s.RetrAsync(remotePath, 0, -1, (buf, count) =>
                    {
                        ms.Write(buf, 0, count);
                        prog.Add(count);
                        return Task.CompletedTask;
                    }, ct).ConfigureAwait(false);
                    prog.Finish();
                    return (ms.ToArray(), Util.MakeResult("download", "", remotePath, "", "stream", n, 1, sw));
                }
                finally
                {
                    await s.CloseAsync().ConfigureAwait(false);
                }
            });

        // ------------------------------------------------------------------ disposal

        /// <summary>Closes the control session. See <see cref="CloseAsync"/>.</summary>
        public async ValueTask DisposeAsync() => await CloseAsync().ConfigureAwait(false);

        /// <summary>Closes the control session without sending <c>QUIT</c>.</summary>
        public void Dispose()
        {
            var s = ctl;
            ctl = null;
            s?.Dispose();
        }

        /// <summary>Describes the configuration without secrets.</summary>
        public override string ToString() =>
            $"FTPFast{{{cfg.Host}:{cfg.Port} user={cfg.Username} tls={cfg.Tls} partSizeMiB={cfg.PartSizeMiB} " +
            $"upload={cfg.UploadConcurrency} download={cfg.DownloadConcurrency} multipart={!cfg.DisableMultipart && cfg.UseXmpExtensions}}}";
    }
}
