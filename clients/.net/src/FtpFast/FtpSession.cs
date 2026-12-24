#nullable enable
using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Net.Security;
using System.Net.Sockets;
using System.Runtime.Serialization;
using System.Runtime.Serialization.Json;
using System.Security.Authentication;
using System.Text;
using System.Text.RegularExpressions;
using System.Threading;
using System.Threading.Tasks;

namespace FtpFast
{
    internal readonly struct Reply
    {
        internal Reply(int code, string message)
        {
            Code = code;
            Message = message;
        }

        internal int Code { get; }

        /// <summary>Full reply text; multi-line replies keep every line, joined with <c>\n</c>.</summary>
        internal string Message { get; }
    }

    /// <summary>A passive data connection (TLS wrapped when PROT P).</summary>
    internal sealed class DataConn : IDisposable
    {
        private readonly TcpClient tcp;
        private int disposed;

        internal DataConn(TcpClient tcp, Stream stream)
        {
            this.tcp = tcp;
            Stream = stream;
        }

        internal Stream Stream { get; }

        /// <summary>Flushes, sends TLS close_notify and half-closes so the server sees EOF.</summary>
        internal async Task FinishWritingAsync()
        {
            await Stream.FlushAsync().ConfigureAwait(false);
            if (Stream is SslStream ssl) await ssl.ShutdownAsync().ConfigureAwait(false);
            try
            {
                tcp.Client.Shutdown(SocketShutdown.Send);
            }
            catch (SocketException)
            {
                // the peer already closed
            }
        }

        public void Dispose()
        {
            if (Interlocked.Exchange(ref disposed, 1) != 0) return;
            try { Stream.Dispose(); } catch { /* best effort */ }
            try { tcp.Dispose(); } catch { /* best effort */ }
        }
    }

    /// <summary>
    /// One authenticated FTP/FTPS control connection. The controller uses one for standard commands and every
    /// transfer worker owns its own.
    /// </summary>
    internal sealed class FtpSession : IDisposable
    {
        // SslProtocols.Tls13 is missing from the netstandard2.1 reference assemblies; the value is stable.
        private const SslProtocols Tls13 = (SslProtocols)12288;
        private static readonly char[] CrLf = { '\r', '\n' };
        private static readonly UTF8Encoding Utf8 = new UTF8Encoding(false);

        private readonly FTPFastConfig cfg;
        private readonly List<DataConn> dataConns = new List<DataConn>();
        private TcpClient tcp = null!;
        private Stream ctl = null!;
        private StreamReader reader = null!;
        private bool dataProtected;
        private CancellationTokenRegistration reg;
        private int disposed;

        private FtpSession(FTPFastConfig cfg) => this.cfg = cfg;

        internal bool Broken { get; private set; }

        internal Dictionary<string, string> Feats { get; private set; } = new Dictionary<string, string>();

        internal bool HasXmp => Feats.ContainsKey("X-MP");

        internal bool HasRestStream => Feats.TryGetValue("REST", out var v) && v.ToUpperInvariant().Contains("STREAM");

        /// <summary>Connects, negotiates explicit FTPS (when enabled), logs in, selects TYPE I and reads FEAT.</summary>
        internal static async Task<FtpSession> OpenAsync(FTPFastConfig cfg, CancellationToken ct)
        {
            ct.ThrowIfCancellationRequested();
            var s = new FtpSession(cfg);
            s.reg = ct.Register(s.Dispose);
            try
            {
                await s.InitAsync(ct).ConfigureAwait(false);
            }
            catch
            {
                s.Dispose();
                ct.ThrowIfCancellationRequested();
                throw;
            }
            return s;
        }

        private static async Task WithTimeout(Task task, int timeoutMs, string what)
        {
            using var cts = new CancellationTokenSource();
            var delay = Task.Delay(timeoutMs, cts.Token);
            if (await Task.WhenAny(task, delay).ConfigureAwait(false) != task)
                throw new FTPFastException($"{what} timed out after {timeoutMs} ms");
            cts.Cancel();
            await task.ConfigureAwait(false);
        }

        private SslClientAuthenticationOptions TlsOptions() => new SslClientAuthenticationOptions
        {
            TargetHost = cfg.Host,
            EnabledSslProtocols = cfg.TlsMinVersion == "1.3" ? Tls13 : (SslProtocols.Tls12 | Tls13),
            RemoteCertificateValidationCallback = cfg.InsecureSkipVerify ? (sender, cert, chain, errors) => true : (RemoteCertificateValidationCallback?)null,
        };

        private async Task<Stream> WrapTlsAsync(Stream inner, string what)
        {
            var ssl = new SslStream(inner, false);
            try
            {
                await WithTimeout(ssl.AuthenticateAsClientAsync(TlsOptions(), CancellationToken.None), cfg.TimeoutMs, what)
                    .ConfigureAwait(false);
            }
            catch (Exception e) when (!(e is FTPFastException) || e.Message.Contains("timed out"))
            {
                ssl.Dispose();
                throw new FTPFastTlsException($"{what} failed: {e.Message}", e);
            }
            return ssl;
        }

        private async Task InitAsync(CancellationToken ct)
        {
            tcp = new TcpClient { NoDelay = true };
            await WithTimeout(tcp.ConnectAsync(cfg.Host, cfg.Port), cfg.TimeoutMs, "connect").ConfigureAwait(false);
            ctl = tcp.GetStream();
            reader = new StreamReader(ctl, Utf8, false, 4096, true);

            var greeting = await ReadReplyAsync(cfg.TimeoutMs).ConfigureAwait(false);
            if (greeting.Code != 220) throw Errors.Reply(greeting.Code, greeting.Message);

            if (cfg.Tls)
            {
                var r = await CmdAsync("AUTH TLS").ConfigureAwait(false);
                if (r.Code != 234) throw new FTPFastTlsException($"AUTH TLS rejected: {r.Code} {r.Message}");
                ctl = await WrapTlsAsync(ctl, "TLS handshake").ConfigureAwait(false);
                reader = new StreamReader(ctl, Utf8, false, 4096, true);
                await ExpectAsync(new[] { 200 }, "PBSZ 0").ConfigureAwait(false);
                await ExpectAsync(new[] { 200 }, "PROT P").ConfigureAwait(false);
                dataProtected = true;
            }

            var u = await CmdAsync("USER " + cfg.Username).ConfigureAwait(false);
            if (u.Code == 331) u = await CmdAsync("PASS " + cfg.Password).ConfigureAwait(false);
            if (u.Code != 230) throw new FTPFastAuthenticationException($"authentication failed: {u.Code} {u.Message}");
            await ExpectAsync(new[] { 200 }, "TYPE I").ConfigureAwait(false);
            var feat = await CmdAsync("FEAT").ConfigureAwait(false);
            if (feat.Code == 211) Feats = ParseFeat(feat.Message);
        }

        internal static Dictionary<string, string> ParseFeat(string msg)
        {
            var d = new Dictionary<string, string>();
            foreach (var line in msg.Split('\n'))
            {
                if (!line.StartsWith(" ", StringComparison.Ordinal)) continue;
                var t = line.Trim();
                int sp = t.IndexOf(' ');
                d[(sp < 0 ? t : t.Substring(0, sp)).ToUpperInvariant()] = sp < 0 ? "" : t.Substring(sp + 1).Trim();
            }
            return d;
        }

        private async Task<string?> ReadLineAsync(int timeoutMs)
        {
            try
            {
                var t = reader.ReadLineAsync();
                if (timeoutMs > 0)
                {
                    try
                    {
                        await WithTimeout(t, timeoutMs, "waiting for the server reply").ConfigureAwait(false);
                    }
                    catch (FTPFastException)
                    {
                        Broken = true;
                        Dispose();
                        throw;
                    }
                }
                return await t.ConfigureAwait(false);
            }
            catch (Exception e) when (e is IOException || e is ObjectDisposedException || e is SocketException || e is InvalidOperationException)
            {
                Broken = true;
                throw new FTPFastException("connection closed: " + e.Message, e);
            }
        }

        private async Task<Reply> ReadReplyAsync(int timeoutMs)
        {
            var lines = new List<string>();
            string terminator = "";
            while (true)
            {
                var line = await ReadLineAsync(timeoutMs).ConfigureAwait(false);
                if (line == null)
                {
                    Broken = true;
                    throw new FTPFastException("connection closed by the server");
                }
                lines.Add(line);
                if (line.Length < 3) continue;
                if (terminator.Length == 0)
                {
                    if (line.Length >= 4 && line[3] == '-')
                    {
                        terminator = line.Substring(0, 3) + " ";
                        continue;
                    }
                    if (!int.TryParse(line.Substring(0, 3), NumberStyles.None, CultureInfo.InvariantCulture, out var code))
                        throw new FTPFastException($"malformed reply \"{line}\"");
                    return new Reply(code, string.Join("\n", lines));
                }
                if (line.StartsWith(terminator, StringComparison.Ordinal))
                    return new Reply(int.Parse(line.Substring(0, 3), CultureInfo.InvariantCulture), string.Join("\n", lines));
            }
        }

        /// <summary>Sends one command and reads its reply. <paramref name="timeoutMs"/> = 0 waits indefinitely.</summary>
        internal async Task<Reply> CmdAsync(string line, int timeoutMs = -1)
        {
            if (timeoutMs < 0) timeoutMs = cfg.TimeoutMs;
            if (line.IndexOfAny(CrLf) >= 0) throw new FTPFastException("invalid FTP command: contains CR/LF");
            if (Broken) throw new FTPFastException("the connection is closed");
            var bytes = Utf8.GetBytes(line + "\r\n");
            try
            {
                await ctl.WriteAsync(bytes, 0, bytes.Length).ConfigureAwait(false);
                await ctl.FlushAsync().ConfigureAwait(false);
            }
            catch (Exception e) when (e is IOException || e is ObjectDisposedException || e is SocketException)
            {
                Broken = true;
                throw new FTPFastException("sending command failed: " + e.Message, e);
            }
            return await ReadReplyAsync(timeoutMs).ConfigureAwait(false);
        }

        /// <summary>Sends a command and requires one of the <paramref name="want"/> reply codes.</summary>
        internal async Task<string> ExpectAsync(int[] want, string line, int timeoutMs = -1)
        {
            var r = await CmdAsync(line, timeoutMs).ConfigureAwait(false);
            if (Array.IndexOf(want, r.Code) < 0) throw Errors.Reply(r.Code, r.Message);
            return r.Message;
        }

        private async Task<TcpClient> OpenDataAsync()
        {
            int port;
            var epsv = await CmdAsync("EPSV").ConfigureAwait(false);
            if (epsv.Code == 229)
            {
                var m = Regex.Match(epsv.Message, @"\(\|\|\|(\d+)\|\)");
                if (!m.Success) throw new FTPFastException($"malformed EPSV reply \"{epsv.Message}\"");
                port = int.Parse(m.Groups[1].Value, CultureInfo.InvariantCulture);
            }
            else
            {
                var pasv = await CmdAsync("PASV").ConfigureAwait(false);
                if (pasv.Code != 227) throw Errors.Reply(pasv.Code, pasv.Message);
                var m = Regex.Match(pasv.Message, @"\((\d+),(\d+),(\d+),(\d+),(\d+),(\d+)\)");
                if (!m.Success) throw new FTPFastException($"malformed PASV reply \"{pasv.Message}\"");
                port = int.Parse(m.Groups[5].Value, CultureInfo.InvariantCulture) * 256 + int.Parse(m.Groups[6].Value, CultureInfo.InvariantCulture);
            }
            // Always connect to the control host (NAT-safe), ignoring any advertised PASV address.
            var c = new TcpClient { NoDelay = true };
            try
            {
                await WithTimeout(c.ConnectAsync(cfg.Host, port), cfg.TimeoutMs, "data connection").ConfigureAwait(false);
            }
            catch
            {
                c.Dispose();
                throw;
            }
            return c;
        }

        /// <summary>
        /// Opens a data connection, issues an optional REST and the transfer command, and returns the (TLS wrapped when
        /// PROT P) data connection after the 150/125 preliminary reply.
        /// </summary>
        private async Task<DataConn> StartTransferAsync(long rest, string command)
        {
            var c = await OpenDataAsync().ConfigureAwait(false);
            DataConn? dc = null;
            try
            {
                if (rest > 0) await ExpectAsync(new[] { 350 }, "REST " + rest).ConfigureAwait(false);
                var r = await CmdAsync(command).ConfigureAwait(false);
                if (r.Code != 150 && r.Code != 125) throw Errors.Reply(r.Code, r.Message);
                Stream s = c.GetStream();
                if (dataProtected) s = await WrapTlsAsync(s, "data channel TLS handshake").ConfigureAwait(false);
                dc = new DataConn(c, s);
                lock (dataConns) dataConns.Add(dc);
                if (Volatile.Read(ref disposed) != 0) dc.Dispose();
                return dc;
            }
            catch
            {
                Broken = true;
                if (dc != null) dc.Dispose();
                else c.Dispose();
                throw;
            }
        }

        private async Task FinishTransferAsync(params int[] ok)
        {
            var r = await ReadReplyAsync(0).ConfigureAwait(false);
            if (Array.IndexOf(ok, r.Code) < 0) throw Errors.Reply(r.Code, r.Message);
        }

        /// <summary>Uploads <paramref name="source"/> with STOR, starting at <paramref name="rest"/>.</summary>
        internal async Task StorAsync(string remotePath, long rest, Stream source, Action<int>? onBytes, CancellationToken ct)
        {
            using var dc = await StartTransferAsync(rest, "STOR " + remotePath).ConfigureAwait(false);
            try
            {
                var buf = new byte[Util.BufferSize];
                int n;
                while ((n = await source.ReadAsync(buf, 0, buf.Length, ct).ConfigureAwait(false)) > 0)
                {
                    await dc.Stream.WriteAsync(buf, 0, n, ct).ConfigureAwait(false);
                    onBytes?.Invoke(n);
                }
                await dc.FinishWritingAsync().ConfigureAwait(false);
                dc.Dispose(); // the sender closes the data connection before the final reply is read
                await FinishTransferAsync(226, 250).ConfigureAwait(false);
            }
            catch
            {
                Broken = true;
                throw;
            }
        }

        /// <summary>
        /// Downloads [offset, offset+length) of <paramref name="remotePath"/>, handing every chunk to <paramref name="write"/>.
        /// <paramref name="length"/> &lt; 0 reads to EOF. Returns the number of bytes received.
        /// </summary>
        internal async Task<long> RetrAsync(string remotePath, long offset, long length, Func<byte[], int, Task> write, CancellationToken ct)
        {
            long n = 0;
            using (var dc = await StartTransferAsync(offset, "RETR " + remotePath).ConfigureAwait(false))
            {
                try
                {
                    var buf = new byte[Util.BufferSize];
                    while (length < 0 || n < length)
                    {
                        int want = length < 0 ? buf.Length : (int)Math.Min(buf.Length, length - n);
                        int got = await dc.Stream.ReadAsync(buf, 0, want, ct).ConfigureAwait(false);
                        if (got <= 0) break;
                        await write(buf, got).ConfigureAwait(false);
                        n += got;
                    }
                }
                catch
                {
                    Broken = true;
                    throw;
                }
            }
            try
            {
                // Closing an interior range early makes the server answer 426/451; that is expected.
                if (length >= 0) await FinishTransferAsync(226, 250, 426, 451).ConfigureAwait(false);
                else await FinishTransferAsync(226, 250).ConfigureAwait(false);
            }
            catch
            {
                Broken = true;
                throw;
            }
            if (length >= 0 && n != length) throw new FTPFastException($"short range read: got {n} of {length} bytes");
            return n;
        }

        /// <summary>Runs LIST or NLST and returns the non-empty lines.</summary>
        internal async Task<List<string>> ListingAsync(string verb, string path, CancellationToken ct)
        {
            string text;
            using (var dc = await StartTransferAsync(0, path.Length == 0 ? verb : verb + " " + path).ConfigureAwait(false))
            {
                try
                {
                    using var ms = new MemoryStream();
                    var buf = new byte[Util.BufferSize];
                    int n;
                    while ((n = await dc.Stream.ReadAsync(buf, 0, buf.Length, ct).ConfigureAwait(false)) > 0) ms.Write(buf, 0, n);
                    text = Utf8.GetString(ms.ToArray());
                }
                catch
                {
                    Broken = true;
                    throw;
                }
            }
            await FinishTransferAsync(226, 250).ConfigureAwait(false);
            var lines = new List<string>();
            foreach (var l in text.Replace("\r\n", "\n").Split('\n'))
                if (l.Length > 0) lines.Add(l);
            return lines;
        }

        internal async Task<string> PwdAsync()
        {
            var msg = await ExpectAsync(new[] { 257 }, "PWD").ConfigureAwait(false);
            int s = msg.IndexOf('"'), e = msg.LastIndexOf('"');
            if (s >= 0 && e > s) return msg.Substring(s + 1, e - s - 1);
            throw new FTPFastException($"malformed PWD reply \"{msg}\"");
        }

        internal async Task<long> SizeAsync(string path)
        {
            var msg = await ExpectAsync(new[] { 213 }, "SIZE " + path).ConfigureAwait(false);
            var parts = msg.Trim().Split(new[] { ' ', '\t', '\n' }, StringSplitOptions.RemoveEmptyEntries);
            if (!long.TryParse(parts[parts.Length - 1], NumberStyles.None, CultureInfo.InvariantCulture, out var n))
                throw new FTPFastException($"malformed SIZE reply \"{msg}\"");
            return n;
        }

        internal async Task<DateTime> MdtmAsync(string path)
        {
            var msg = await ExpectAsync(new[] { 213 }, "MDTM " + path).ConfigureAwait(false);
            var parts = msg.Trim().Split(new[] { ' ', '\t', '\n' }, StringSplitOptions.RemoveEmptyEntries);
            var v = parts[parts.Length - 1];
            if (v.Length < 14 || !DateTime.TryParseExact(v.Substring(0, 14), "yyyyMMddHHmmss", CultureInfo.InvariantCulture,
                    DateTimeStyles.AssumeUniversal | DateTimeStyles.AdjustToUniversal, out var t))
                throw new FTPFastException($"malformed MDTM reply \"{msg}\"");
            return t;
        }

        internal async Task MkdirAllAsync(string path)
        {
            string cur = path.StartsWith("/", StringComparison.Ordinal) ? "/" : "";
            Exception? lastErr = null;
            foreach (var seg in path.Split('/'))
            {
                if (seg.Length == 0) continue;
                cur = cur.Length == 0 || cur == "/" ? cur + seg : cur + "/" + seg;
                try
                {
                    await ExpectAsync(new[] { 257 }, "MKD " + cur).ConfigureAwait(false);
                    lastErr = null;
                }
                catch (FTPFastReplyException e)
                {
                    lastErr = e;
                }
            }
            if (lastErr != null)
            {
                // The final segment may already exist; confirm with a CWD round trip.
                try
                {
                    var wd = await PwdAsync().ConfigureAwait(false);
                    await ExpectAsync(new[] { 250 }, "CWD " + cur).ConfigureAwait(false);
                    await ExpectAsync(new[] { 250 }, "CWD " + wd).ConfigureAwait(false);
                    return;
                }
                catch (FTPFastReplyException)
                {
                    throw lastErr;
                }
            }
        }

        /// <summary>SITE MPINIT: starts (or idempotently resumes) a server-side multipart upload.</summary>
        internal async Task<(string UploadId, long PartSize)> MpInitAsync(long partSize, long totalSize, string remotePath)
        {
            var msg = await ExpectAsync(new[] { 200 }, $"SITE MPINIT {partSize} {totalSize} {remotePath}").ConfigureAwait(false);
            var id = Regex.Match(msg, @"upload_id=(\S+)");
            if (!id.Success) throw new FTPFastException($"MPINIT reply missing upload_id: \"{msg}\"");
            var ps = Regex.Match(msg, @"part_size=(\d+)");
            return (id.Groups[1].Value, ps.Success ? long.Parse(ps.Groups[1].Value, CultureInfo.InvariantCulture) : partSize);
        }

        /// <summary>SITE MPPART + STOR: arms part <paramref name="partNum"/> and streams its bytes.</summary>
        internal async Task MpPartStorAsync(string uploadId, int partNum, long size, string sha256Hex, string remotePath, Stream source, CancellationToken ct)
        {
            await ExpectAsync(new[] { 200 }, $"SITE MPPART {uploadId} {partNum} {size} {sha256Hex}").ConfigureAwait(false);
            await StorAsync(remotePath, 0, source, null, ct).ConfigureAwait(false);
        }

        /// <summary>SITE MPCOMPLETE: commits the upload (no reply timeout; may take a while).</summary>
        internal Task MpCompleteAsync(string uploadId) => ExpectAsync(new[] { 200 }, "SITE MPCOMPLETE " + uploadId, 0);

        /// <summary>SITE MPSTATUS: the server's view of the upload for <paramref name="remotePath"/>, or null.</summary>
        internal async Task<MultipartStatus?> MpStatusAsync(string remotePath)
        {
            var r = await CmdAsync("SITE MPSTATUS " + remotePath).ConfigureAwait(false);
            if (r.Code == 450) return null;
            if (r.Code != 200) throw Errors.Reply(r.Code, r.Message);
            int i = r.Message.IndexOf('{');
            if (i < 0) throw new FTPFastException($"MPSTATUS reply missing JSON: \"{r.Message}\"");
            try
            {
                var ser = new DataContractJsonSerializer(typeof(MultipartStatus));
                using var ms = new MemoryStream(Utf8.GetBytes(r.Message.Substring(i)));
                return (MultipartStatus?)ser.ReadObject(ms);
            }
            catch (SerializationException e)
            {
                throw new FTPFastException("cannot decode MPSTATUS reply: " + e.Message, e);
            }
        }

        /// <summary>SITE MPABORT: aborts the upload for <paramref name="remotePath"/> and returns its id.</summary>
        internal async Task<string> MpAbortAsync(string remotePath)
        {
            var r = await CmdAsync("SITE MPABORT " + remotePath).ConfigureAwait(false);
            if (r.Code == 450) throw new FTPFastNoUploadException("no active multipart upload for " + remotePath);
            if (r.Code != 200) throw Errors.Reply(r.Code, r.Message);
            var m = Regex.Match(r.Message, @"upload_id=(\S+)");
            return m.Success ? m.Groups[1].Value : "";
        }

        /// <summary>Sends QUIT (best effort) and closes the connection.</summary>
        internal async Task CloseAsync()
        {
            if (!Broken && Volatile.Read(ref disposed) == 0)
            {
                try
                {
                    await CmdAsync("QUIT", 2000).ConfigureAwait(false);
                }
                catch
                {
                    // best effort
                }
            }
            Dispose();
        }

        /// <summary>Closes every socket immediately; the session cannot be used afterwards.</summary>
        public void Dispose()
        {
            Broken = true;
            if (Interlocked.Exchange(ref disposed, 1) != 0) return;
            reg.Dispose();
            lock (dataConns)
            {
                foreach (var d in dataConns) d.Dispose();
                dataConns.Clear();
            }
            try { ctl?.Dispose(); } catch { /* best effort */ }
            try { tcp?.Dispose(); } catch { /* best effort */ }
        }
    }
}
