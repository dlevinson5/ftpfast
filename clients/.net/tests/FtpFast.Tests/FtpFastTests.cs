#nullable enable
using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using Xunit;

namespace FtpFast.Tests
{
    /// <summary>Marks an integration test; it is skipped unless FTPFAST_TEST_HOST is set.</summary>
    public sealed class IntegrationFactAttribute : FactAttribute
    {
        public IntegrationFactAttribute()
        {
            if (string.IsNullOrEmpty(Environment.GetEnvironmentVariable("FTPFAST_TEST_HOST")))
                Skip = "set FTPFAST_TEST_HOST (and optionally _PORT, _USER, _PASSWORD, _INSECURE) to run integration tests";
        }
    }

    public class UnitTests
    {
        [Fact]
        public void DefaultsMatchTheSpecification()
        {
            var c = FTPFastConfig.Default();
            Assert.Equal("127.0.0.1", c.Host);
            Assert.Equal(2121, c.Port);
            Assert.True(c.Tls);
            Assert.Equal("1.2", c.TlsMinVersion);
            Assert.False(c.InsecureSkipVerify);
            Assert.Equal(16, c.PartSizeMiB);
            Assert.Equal(16, c.UploadConcurrency);
            Assert.Equal(16, c.DownloadConcurrency);
            Assert.False(c.DisableMultipart);
            Assert.True(c.UseXmpExtensions);
            Assert.Equal(30000, c.TimeoutMs);
        }

        [Fact]
        public void ResolveClampsAndValidates()
        {
            Assert.Equal(5, new FTPFastConfig { PartSizeMiB = 1 }.Resolve().PartSizeMiB);
            Assert.Equal(5120, new FTPFastConfig { PartSizeMiB = 99999 }.Resolve().PartSizeMiB);
            Assert.Equal(16, new FTPFastConfig { PartSizeMiB = 0 }.Resolve().PartSizeMiB);
            Assert.Equal(16, new FTPFastConfig { UploadConcurrency = -3 }.Resolve().UploadConcurrency);
            Assert.Equal(30000, new FTPFastConfig { TimeoutMs = 0 }.Resolve().TimeoutMs);
            Assert.False(new FTPFastConfig { Tls = false }.Resolve().Tls);
            Assert.Throws<FTPFastConfigException>(() => new FTPFastConfig { Port = 70000 }.Resolve());
            Assert.Throws<FTPFastConfigException>(() => new FTPFastConfig { TlsMinVersion = "1.0" }.Resolve());
            Assert.Throws<FTPFastConfigException>(() => new FTPFastConfig { PasswordFile = "/nonexistent/pw" }.Resolve());
            Assert.IsAssignableFrom<FTPFastException>(Assert.Throws<FTPFastConfigException>(() => new FTPFast(new FTPFastConfig { Port = -1 })));
        }

        [Fact]
        public void ConfigIsCopiedByTheController()
        {
            var cfg = new FTPFastConfig { Host = "a.example.com" };
            var ff = new FTPFast(cfg);
            cfg.Host = "changed";
            Assert.Equal("a.example.com", ff.Config.Host);
        }

        [Fact]
        public void PasswordSourcesExplicitThenFileThenEnvironment()
        {
            var pw = Path.Combine(Path.GetTempPath(), "ftpfast-pw-" + Guid.NewGuid().ToString("N"));
            File.WriteAllText(pw, "from-file\n");
            var saved = Environment.GetEnvironmentVariable("FTPFAST_PASSWORD");
            try
            {
                Environment.SetEnvironmentVariable("FTPFAST_PASSWORD", null);
                Assert.Equal("from-file", new FTPFastConfig { PasswordFile = pw }.Resolve().Password);
                Environment.SetEnvironmentVariable("FTPFAST_PASSWORD", "from-env");
                Assert.Equal("from-env", new FTPFastConfig().Resolve().Password);
                Assert.Equal("explicit", new FTPFastConfig { Password = "explicit", PasswordFile = pw }.Resolve().Password);
            }
            finally
            {
                Environment.SetEnvironmentVariable("FTPFAST_PASSWORD", saved);
                File.Delete(pw);
            }
        }

        [Fact]
        public void ErrorCategories()
        {
            var nf = Errors.Reply(550, "550 No such file");
            Assert.IsType<FTPFastNotFoundException>(nf);
            Assert.IsAssignableFrom<FTPFastReplyException>(nf);
            Assert.Equal(550, nf.Code);
            Assert.Equal("No such file", nf.ReplyMessage);
            Assert.IsNotType<FTPFastNotFoundException>(Errors.Reply(530, "530 no"));
            Assert.IsAssignableFrom<FTPFastException>(new FTPFastAuthenticationException("x"));
        }

        [Fact]
        public void PlanParts()
        {
            Assert.Empty(Util.PlanParts(0, 10));
            var p = Util.PlanParts(25, 10);
            Assert.Equal(3, p.Count);
            Assert.Equal((1, 0L, 10L), (p[0].Number, p[0].Offset, p[0].Size));
            Assert.Equal((3, 20L, 5L), (p[2].Number, p[2].Offset, p[2].Size));
            Assert.Equal(2, Util.PlanParts(20, 10).Count);
        }

        [Fact]
        public void ParseListLine()
        {
            var now = new DateTime(2026, 12, 23, 12, 0, 0, DateTimeKind.Utc);
            var f = Util.ParseListLine("-rw-r--r-- 1 ftp ftp      1048576 Dec 19 23:00 my file.bin", now);
            Assert.Equal("my file.bin", f.Name);
            Assert.Equal(1048576, f.Size);
            Assert.False(f.IsDirectory);
            Assert.Equal("-rw-r--r--", f.Permissions);
            Assert.Equal(new DateTime(2026, 12, 19, 23, 0, 0, DateTimeKind.Utc), f.ModifiedTime);
            var d = Util.ParseListLine("drwxr-xr-x 1 ftp ftp            0 Jan  2  2024 sub", now);
            Assert.True(d.IsDirectory);
            Assert.Equal("sub", d.Name);
            Assert.Equal(2024, d.ModifiedTime!.Value.Year);
            Assert.Equal(2025, Util.ParseListLine("-rw-r--r-- 1 ftp ftp 1 Dec 30 10:00 old", now).ModifiedTime!.Value.Year);
            var l = Util.ParseListLine("lrwxrwxrwx 1 ftp ftp 4 Dec 19 23:00 link -> target", now);
            Assert.True(l.IsSymlink);
            Assert.Equal("link", l.Name);
            var bad = Util.ParseListLine("garbage line", now);
            Assert.Equal("garbage line", bad.Name);
            Assert.Equal(0, bad.Size);
        }

        [Fact]
        public void ParseFeat()
        {
            var m = FtpSession.ParseFeat("211-Features:\n X-MP INIT;PART\n REST STREAM\n UTF8\n211 End");
            Assert.Equal("INIT;PART", m["X-MP"]);
            Assert.Equal("STREAM", m["REST"]);
            Assert.Equal("", m["UTF8"]);
        }

        [Fact]
        public void TrackerIsMonotonicAndEmitsTheFinalCallbackOnce()
        {
            var calls = new List<long>();
            var t = new Tracker((d, total) => calls.Add(d), 10);
            t.Add(4);
            t.Add(6);
            t.Finish();
            Assert.Equal(new long[] { 4, 10 }, calls.ToArray());
            int z = 0;
            new Tracker((d, total) => z++, 0).Finish();
            Assert.Equal(1, z);
        }

        [Fact]
        public async Task ConnectFailureIsAnFtpFastException()
        {
            await using var ff = new FTPFast(new FTPFastConfig { Port = 1, TimeoutMs = 2000 });
            await Assert.ThrowsAnyAsync<FTPFastException>(() => ff.ConnectAsync());
        }
    }

    public class IntegrationTests
    {
        private static FTPFastConfig Config()
        {
            return new FTPFastConfig
            {
                Host = Environment.GetEnvironmentVariable("FTPFAST_TEST_HOST") ?? "127.0.0.1",
                Port = int.Parse(Environment.GetEnvironmentVariable("FTPFAST_TEST_PORT") ?? "2121"),
                Username = Environment.GetEnvironmentVariable("FTPFAST_TEST_USER") ?? "test",
                Password = Environment.GetEnvironmentVariable("FTPFAST_TEST_PASSWORD") ?? "password",
                InsecureSkipVerify = Environment.GetEnvironmentVariable("FTPFAST_TEST_INSECURE") == "1",
                PartSizeMiB = 5,
                UploadConcurrency = 4,
                DownloadConcurrency = 4,
            };
        }

        private static string Uniq() => Guid.NewGuid().ToString("N").Substring(0, 10);

        private static byte[] RandomBytes(int n)
        {
            var b = new byte[n];
            using var rng = RandomNumberGenerator.Create();
            rng.GetBytes(b);
            return b;
        }

        [IntegrationFact]
        public async Task ControlOperations()
        {
            await using var ff = new FTPFast(Config());
            var dir = "/sdk-cs-ctl-" + Uniq();
            await ff.ConnectAsync();
            Assert.True(ff.IsConnected);
            Assert.True(await ff.SupportsMultipartAsync());
            Assert.True((await ff.FeaturesAsync()).ContainsKey("X-MP"));
            await ff.NoopAsync();
            await ff.MkdirAllAsync(dir + "/a/b");
            await ff.MkdirAllAsync(dir + "/a/b"); // existing directories are tolerated
            Assert.True(await ff.ExistsAsync(dir + "/a"));
            Assert.False(await ff.ExistsAsync(dir + "/nope"));

            var data = Encoding.UTF8.GetBytes("hello ftpfast");
            await ff.UploadBytesAsync(data, dir + "/a/hello one.txt");
            var entries = (await ff.ListAsync(dir + "/a")).ToDictionary(e => e.Name);
            Assert.Equal(data.Length, entries["hello one.txt"].Size);
            Assert.True(entries["b"].IsDirectory);
            Assert.Equal(2, (await ff.ListNamesAsync(dir + "/a")).Count);
            Assert.Equal(data.Length, await ff.SizeAsync(dir + "/a/hello one.txt"));
            Assert.True(DateTime.UtcNow - await ff.ModifiedTimeAsync(dir + "/a/hello one.txt") < TimeSpan.FromHours(24));
            await ff.RenameAsync(dir + "/a/hello one.txt", dir + "/a/two.txt");
            var (got, res) = await ff.DownloadBytesAsync(dir + "/a/two.txt");
            Assert.Equal(data, got);
            Assert.Equal("stream", res.Mode);
            await ff.CwdAsync(dir + "/a");
            Assert.Equal(dir + "/a", await ff.PwdAsync());
            await ff.CdupAsync();
            await ff.DeleteAsync(dir + "/a/two.txt");
            await Assert.ThrowsAsync<FTPFastNotFoundException>(() => ff.SizeAsync(dir + "/a/two.txt"));
            foreach (var d in new[] { dir + "/a/b", dir + "/a", dir }) await ff.RmdirAsync(d);
            await Assert.ThrowsAsync<FTPFastNoUploadException>(() => ff.MultipartAbortAsync(dir + "/none"));
            Assert.Null(await ff.MultipartStatusAsync(dir + "/none"));
            await ff.CloseAsync();
            Assert.False(ff.IsConnected);
        }

        [IntegrationFact]
        public async Task MultipartRangeAndStreamTransfers()
        {
            await using var ff = new FTPFast(Config());
            var tmp = Path.Combine(Path.GetTempPath(), "ftpfast-cs-" + Uniq());
            Directory.CreateDirectory(tmp);
            try
            {
                var data = RandomBytes(12 * 1024 * 1024 + 123); // 3 parts of 5 MiB
                var local = Path.Combine(tmp, "src.bin");
                File.WriteAllBytes(local, data);
                var remote = $"/sdk-cs-xfer-{Uniq()}.bin";

                long last = 0;
                var res = await ff.UploadFileAsync(local, remote, new TransferOptions
                {
                    OnProgress = (d, total) =>
                    {
                        Assert.True(d >= Interlocked.Read(ref last), "progress must not go backwards");
                        Assert.Equal(data.Length, total);
                        Interlocked.Exchange(ref last, d);
                    },
                });
                Assert.Equal("multipart", res.Mode);
                Assert.Equal(3, res.Parts);
                Assert.Equal(data.Length, res.BytesTransferred);
                Assert.NotEmpty(res.UploadId);
                Assert.Equal(data.Length, Interlocked.Read(ref last));
                Assert.Equal(data.Length, await ff.SizeAsync(remote));

                var dl = Path.Combine(tmp, "nested", "dl.bin");
                var dres = await ff.DownloadFileAsync(remote, dl);
                Assert.Equal("range", dres.Mode);
                Assert.Equal(3, dres.Parts);
                Assert.Equal(data, File.ReadAllBytes(dl));
                Assert.False(File.Exists(dl + ".ftpfast.part"));

                var single = new TransferOptions { Multipart = false };
                var remote2 = remote + ".single";
                var sres = await ff.UploadFileAsync(local, remote2, single);
                Assert.Equal("stream", sres.Mode);
                Assert.Equal(1, sres.Parts);
                var dl2 = Path.Combine(tmp, "dl2.bin");
                Assert.Equal("stream", (await ff.DownloadFileAsync(remote2, dl2, single)).Mode);
                Assert.Equal(data, File.ReadAllBytes(dl2));

                var empty = remote + ".empty";
                await ff.UploadBytesAsync(Array.Empty<byte>(), empty);
                Assert.Equal(0, await ff.SizeAsync(empty));

                await Assert.ThrowsAsync<FTPFastNotFoundException>(() => ff.DownloadFileAsync("/does-not-exist.bin", Path.Combine(tmp, "x.bin")));
                foreach (var r in new[] { remote, remote2, empty }) await ff.DeleteAsync(r);
            }
            finally
            {
                Directory.Delete(tmp, true);
            }
        }

        [IntegrationFact]
        public async Task ResumeAndAbort()
        {
            var cfg = Config();
            await using var ff = new FTPFast(cfg);
            var tmp = Path.Combine(Path.GetTempPath(), "ftpfast-cs-" + Uniq());
            Directory.CreateDirectory(tmp);
            try
            {
                const long partMiB = 5 * 1024 * 1024;
                var data = RandomBytes(11 * 1024 * 1024); // 3 parts of 5 MiB
                var local = Path.Combine(tmp, "r.bin");
                File.WriteAllBytes(local, data);
                var remote = $"/sdk-cs-resume-{Uniq()}.bin";

                // Seed the server with only part 2, using the SDK's own protocol layer.
                var resolved = cfg.Resolve();
                string id;
                var s = await FtpSession.OpenAsync(resolved, CancellationToken.None);
                try
                {
                    (id, _) = await s.MpInitAsync(partMiB, data.Length, remote);
                    var part2 = data.Skip((int)partMiB).Take((int)partMiB).ToArray();
                    string hex;
                    using (var sha = SHA256.Create()) hex = Util.ToHex(sha.ComputeHash(part2));
                    await s.MpPartStorAsync(id, 2, part2.Length, hex, remote, new MemoryStream(part2), CancellationToken.None);
                }
                finally
                {
                    await s.CloseAsync();
                }

                var st = await ff.MultipartStatusAsync(remote);
                Assert.NotNull(st);
                Assert.Equal(id, st!.UploadId);
                Assert.Equal(new[] { 2 }, st.CompletedParts.ToArray());

                long progressed = 0;
                var res = await ff.ResumeUploadAsync(local, remote, new TransferOptions { OnProgress = (d, _) => Interlocked.Exchange(ref progressed, d) });
                Assert.Equal(id, res.UploadId);
                Assert.Equal("multipart", res.Mode);
                Assert.Equal(data.Length, Interlocked.Read(ref progressed));
                var dl = Path.Combine(tmp, "r.dl");
                await ff.DownloadFileAsync(remote, dl);
                Assert.Equal(data, File.ReadAllBytes(dl));
                await ff.DeleteAsync(remote);

                // A second in-flight upload that we abort.
                var remote3 = remote + ".abort";
                var s2 = await FtpSession.OpenAsync(resolved, CancellationToken.None);
                string id3;
                try
                {
                    (id3, _) = await s2.MpInitAsync(partMiB, data.Length, remote3);
                }
                finally
                {
                    await s2.CloseAsync();
                }
                Assert.Equal(id3, await ff.MultipartAbortAsync(remote3));
                Assert.Null(await ff.MultipartStatusAsync(remote3));
            }
            finally
            {
                Directory.Delete(tmp, true);
            }
        }

        [IntegrationFact]
        public async Task WrongPasswordIsAnAuthenticationException()
        {
            var cfg = Config();
            cfg.Password = "definitely-wrong";
            await using var ff = new FTPFast(cfg);
            await Assert.ThrowsAsync<FTPFastAuthenticationException>(() => ff.ConnectAsync());
        }

        [IntegrationFact]
        public async Task CancellationIsReportedAsOperationCanceled()
        {
            await using var ff = new FTPFast(Config());
            using var pre = new CancellationTokenSource();
            pre.Cancel();
            await Assert.ThrowsAnyAsync<OperationCanceledException>(() => ff.UploadBytesAsync(new byte[] { 1 }, "/sdk-cs-cancel.txt", null, pre.Token));

            // Abort in the middle of a multipart upload.
            var tmp = Path.Combine(Path.GetTempPath(), "ftpfast-cs-" + Uniq());
            Directory.CreateDirectory(tmp);
            var remote = $"/sdk-cs-cancel-{Uniq()}.bin";
            try
            {
                var local = Path.Combine(tmp, "big.bin");
                File.WriteAllBytes(local, RandomBytes(30 * 1024 * 1024));
                using var cts = new CancellationTokenSource();
                var task = ff.UploadFileAsync(local, remote, new TransferOptions { OnProgress = (d, t) => cts.Cancel() }, cts.Token);
                var finished = await Task.WhenAny(task, Task.Delay(TimeSpan.FromSeconds(30)));
                Assert.True(finished == task, "a cancelled upload must not hang");
                await Assert.ThrowsAnyAsync<OperationCanceledException>(() => task);
            }
            finally
            {
                try { await ff.MultipartAbortAsync(remote); } catch (FTPFastException) { }
                Directory.Delete(tmp, true);
            }
        }
    }
}
