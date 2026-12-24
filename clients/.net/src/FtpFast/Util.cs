#nullable enable
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.IO;
using System.Runtime.ExceptionServices;
using System.Security.Cryptography;
using System.Text.RegularExpressions;
using System.Threading;
using System.Threading.Tasks;

namespace FtpFast
{
    internal readonly struct PartSpec
    {
        public PartSpec(int number, long offset, long size)
        {
            Number = number;
            Offset = offset;
            Size = size;
        }

        public int Number { get; }
        public long Offset { get; }
        public long Size { get; }
    }

    internal static class Util
    {
        internal const int BufferSize = 256 * 1024;

        /// <summary>Partitions [0,total) into 1-indexed parts of <paramref name="partSize"/> bytes.</summary>
        internal static List<PartSpec> PlanParts(long total, long partSize)
        {
            var parts = new List<PartSpec>();
            if (total <= 0 || partSize <= 0) return parts;
            long offset = 0;
            for (int i = 1; offset < total; i++)
            {
                long size = Math.Min(partSize, total - offset);
                parts.Add(new PartSpec(i, offset, size));
                offset += size;
            }
            return parts;
        }

        [ThreadStatic] private static Random? rnd;

        /// <summary>Exponential backoff with jitter: 150 ms base, doubling, plus up to 100 ms.</summary>
        internal static Task BackoffAsync(int attempt, CancellationToken ct)
        {
            rnd ??= new Random(Guid.NewGuid().GetHashCode());
            return Task.Delay((150 << attempt) + rnd.Next(100), ct);
        }

        internal static TransferResult MakeResult(string direction, string local, string remote, string uploadId, string mode,
            long bytes, int parts, Stopwatch sw)
        {
            long ms = sw.ElapsedMilliseconds;
            return new TransferResult
            {
                Direction = direction,
                LocalPath = local,
                RemotePath = remote,
                UploadId = uploadId,
                BytesTransferred = bytes,
                Parts = parts,
                Mode = mode,
                DurationMs = ms,
                ThroughputMBps = ms > 0 ? bytes / 1e6 / (ms / 1000.0) : 0,
            };
        }

        /// <summary>SHA-256 (lowercase hex) of <paramref name="length"/> bytes read from <paramref name="src"/> at <paramref name="offset"/>.</summary>
        internal static async Task<(string Hex, long Bytes)> Sha256RangeAsync(ISource src, long offset, long length, CancellationToken ct)
        {
            using var sha = SHA256.Create();
            using var s = src.Open(offset, length);
            var buf = new byte[BufferSize];
            long total = 0;
            int n;
            while ((n = await s.ReadAsync(buf, 0, buf.Length, ct).ConfigureAwait(false)) > 0)
            {
                sha.TransformBlock(buf, 0, n, null, 0);
                total += n;
            }
            sha.TransformFinalBlock(Array.Empty<byte>(), 0, 0);
            return (ToHex(sha.Hash!), total);
        }

        internal static string ToHex(byte[] bytes)
        {
            var c = new char[bytes.Length * 2];
            const string hex = "0123456789abcdef";
            for (int i = 0; i < bytes.Length; i++)
            {
                c[i * 2] = hex[bytes[i] >> 4];
                c[i * 2 + 1] = hex[bytes[i] & 15];
            }
            return new string(c);
        }

        private static readonly Regex ListRe = new Regex(
            @"^([\-dlcbps])([rwxsStT\-]{9})[+@.]?\s+\d+\s+\S+\s+\S+\s+(\d+)\s+(\w{3})\s+(\d{1,2})\s+(\d{2}:\d{2}|\d{4})\s(.+)$",
            RegexOptions.Compiled | RegexOptions.CultureInvariant);

        private static readonly string[] Months = { "jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec" };

        /// <summary>Parses a Unix style LIST line; unparseable lines keep <c>Name = Raw</c>.</summary>
        internal static FileEntry ParseListLine(string line, DateTime now)
        {
            var e = new FileEntry { Name = line, Raw = line };
            var m = ListRe.Match(line);
            if (!m.Success) return e;
            e.Permissions = m.Groups[1].Value + m.Groups[2].Value;
            e.IsDirectory = m.Groups[1].Value == "d";
            e.IsSymlink = m.Groups[1].Value == "l";
            e.Size = long.Parse(m.Groups[3].Value, CultureInfo.InvariantCulture);
            e.Name = m.Groups[7].Value;
            if (e.IsSymlink)
            {
                int i = e.Name.IndexOf(" -> ", StringComparison.Ordinal);
                if (i >= 0) e.Name = e.Name.Substring(0, i);
            }
            e.ModifiedTime = ParseListTime(m.Groups[4].Value, int.Parse(m.Groups[5].Value, CultureInfo.InvariantCulture),
                m.Groups[6].Value, now);
            return e;
        }

        private static DateTime? ParseListTime(string mon, int day, string timeOrYear, DateTime now)
        {
            int month = Array.IndexOf(Months, mon.ToLowerInvariant()) + 1;
            if (month == 0) return null;
            try
            {
                if (timeOrYear.Contains(":"))
                {
                    var hm = timeOrYear.Split(':');
                    var t = new DateTime(now.Year, month, day, int.Parse(hm[0], CultureInfo.InvariantCulture),
                        int.Parse(hm[1], CultureInfo.InvariantCulture), 0, DateTimeKind.Utc);
                    if (t > now.AddDays(1)) t = t.AddYears(-1);
                    return t;
                }
                return new DateTime(int.Parse(timeOrYear, CultureInfo.InvariantCulture), month, day, 0, 0, 0, DateTimeKind.Utc);
            }
            catch (ArgumentOutOfRangeException)
            {
                return null;
            }
        }
    }

    /// <summary>Serialises progress callbacks and keeps <c>done</c> monotonic.</summary>
    internal sealed class Tracker
    {
        private readonly ProgressCallback? cb;
        private readonly object gate = new object();
        private long done;
        private long last = -1;

        internal Tracker(ProgressCallback? cb, long total)
        {
            this.cb = cb;
            Total = total;
        }

        internal long Total { get; }

        internal void Add(long n)
        {
            if (n <= 0) return;
            lock (gate)
            {
                done += n;
                if (Total >= 0 && done > Total) done = Total;
                Emit(done, Total);
            }
        }

        /// <summary>Emits the final (total,total) callback unless it was already reported.</summary>
        internal void Finish()
        {
            lock (gate)
            {
                long total = Total < 0 ? done : Total;
                if (last != total) Emit(total, total);
            }
        }

        private void Emit(long d, long t)
        {
            last = d;
            try
            {
                cb?.Invoke(d, t);
            }
            catch
            {
                // a failing progress callback must never break a transfer
            }
        }
    }

    /// <summary>A byte source that can be read by range.</summary>
    internal interface ISource
    {
        long Length { get; }

        /// <summary>Opens a forward-only stream over [offset, offset+length).</summary>
        Stream Open(long offset, long length);
    }

    internal sealed class FileSource : ISource
    {
        private readonly string path;

        internal FileSource(string path)
        {
            this.path = path;
            var info = new FileInfo(path);
            if (!info.Exists) throw new FileNotFoundException("file not found", path);
            Length = info.Length;
        }

        public long Length { get; }

        public Stream Open(long offset, long length)
        {
            var fs = new FileStream(path, FileMode.Open, FileAccess.Read, FileShare.ReadWrite, Util.BufferSize,
                FileOptions.Asynchronous | FileOptions.SequentialScan);
            fs.Seek(offset, SeekOrigin.Begin);
            return new LimitedStream(fs, length);
        }
    }

    internal sealed class BufferSource : ISource
    {
        private readonly byte[] data;

        internal BufferSource(byte[] data) => this.data = data;

        public long Length => data.Length;

        public Stream Open(long offset, long length) => new MemoryStream(data, (int)offset, (int)length, false);
    }

    /// <summary>Read-only stream that exposes at most <c>length</c> bytes of the inner stream.</summary>
    internal sealed class LimitedStream : Stream
    {
        private readonly Stream inner;
        private long remaining;

        internal LimitedStream(Stream inner, long length)
        {
            this.inner = inner;
            remaining = length;
        }

        public override bool CanRead => true;
        public override bool CanSeek => false;
        public override bool CanWrite => false;
        public override long Length => throw new NotSupportedException();
        public override long Position { get => throw new NotSupportedException(); set => throw new NotSupportedException(); }
        public override void Flush() { }
        public override long Seek(long offset, SeekOrigin origin) => throw new NotSupportedException();
        public override void SetLength(long value) => throw new NotSupportedException();
        public override void Write(byte[] buffer, int offset, int count) => throw new NotSupportedException();

        public override int Read(byte[] buffer, int offset, int count)
        {
            if (remaining <= 0) return 0;
            int n = inner.Read(buffer, offset, (int)Math.Min(count, remaining));
            remaining -= n;
            return n;
        }

        public override async Task<int> ReadAsync(byte[] buffer, int offset, int count, CancellationToken ct)
        {
            if (remaining <= 0) return 0;
            int n = await inner.ReadAsync(buffer, offset, (int)Math.Min(count, remaining), ct).ConfigureAwait(false);
            remaining -= n;
            return n;
        }

        protected override void Dispose(bool disposing)
        {
            if (disposing) inner.Dispose();
            base.Dispose(disposing);
        }
    }

    /// <summary>A pool worker that owns per-worker state such as a session.</summary>
    internal abstract class Worker<T>
    {
        internal abstract Task RunAsync(T item, CancellationToken ct);

        internal virtual Task CloseAsync() => Task.CompletedTask;
    }

    internal static class WorkerPool
    {
        /// <summary>
        /// Runs <paramref name="items"/> on up to <paramref name="concurrency"/> workers. The first error cancels the
        /// other workers (through the token handed to them) and is rethrown; a parent cancellation throws
        /// <see cref="OperationCanceledException"/>.
        /// </summary>
        internal static async Task RunAsync<T>(IReadOnlyList<T> items, int concurrency, CancellationToken parent, Func<Worker<T>> factory)
        {
            if (items.Count == 0) return;
            parent.ThrowIfCancellationRequested();
            using var cts = CancellationTokenSource.CreateLinkedTokenSource(parent);
            int next = -1;
            Exception? first = null;
            var gate = new object();
            int n = Math.Min(concurrency, items.Count);
            var tasks = new List<Task>(n);
            for (int i = 0; i < n; i++)
            {
                tasks.Add(Task.Run(async () =>
                {
                    var w = factory();
                    try
                    {
                        while (!cts.IsCancellationRequested)
                        {
                            int idx = Interlocked.Increment(ref next);
                            if (idx >= items.Count) break;
                            try
                            {
                                await w.RunAsync(items[idx], cts.Token).ConfigureAwait(false);
                            }
                            catch (Exception e)
                            {
                                lock (gate)
                                {
                                    if (first == null) first = e;
                                }
                                cts.Cancel();
                            }
                        }
                    }
                    finally
                    {
                        await w.CloseAsync().ConfigureAwait(false);
                    }
                }));
            }
            await Task.WhenAll(tasks).ConfigureAwait(false);
            parent.ThrowIfCancellationRequested();
            if (first != null) ExceptionDispatchInfo.Capture(first).Throw();
        }
    }
}
