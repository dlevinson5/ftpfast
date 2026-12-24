// Uploads a large file to an ftpfast server twice, once as a plain single-stream FTP upload and once with
// ftpfast's multipart delivery, and compares the elapsed times.
//
// Configuration comes from environment variables (all optional):
//
//   FTPFAST_HOST         server host                 (default 127.0.0.1)
//   FTPFAST_PORT         server port                 (default 2121)
//   FTPFAST_USER         user name                   (default test)
//   FTPFAST_PASSWORD     password                    (default password)
//   FTPFAST_INSECURE     0 = verify the TLS certificate (default 1: the test
//                        server uses a self-signed certificate)
//   FTPFAST_NO_TLS       1 = plain FTP, no TLS       (default 0)
//   FTPFAST_REMOTE_DIR   remote folder for the uploads       (default /uploads)
//   FTPFAST_FILE_MB      size of the test file in MB (default 500)
//   FTPFAST_PART_MIB     multipart part size in MiB  (default 16)
//   FTPFAST_CONCURRENCY  parallel part uploads       (default 16)
//
// Run it with:  dotnet run -c Release
#nullable enable
using System;
using System.Diagnostics;
using System.IO;
using System.Security.Cryptography;
using System.Threading.Tasks;
using FtpFast;

namespace UploadComparison
{
    internal static class Program
    {
        private static string Env(string key, string def)
        {
            var v = Environment.GetEnvironmentVariable(key);
            return string.IsNullOrEmpty(v) ? def : v;
        }

        private static int EnvInt(string key, int def) =>
            int.TryParse(Environment.GetEnvironmentVariable(key), out var n) && n > 0 ? n : def;

        /// <summary>Writes <paramref name="sizeMB"/> megabytes of random data (a 4 MiB random block repeated) to a temporary file.</summary>
        private static string MakeTestFile(int sizeMB)
        {
            var path = Path.Combine(Path.GetTempPath(), "ftpfast-example-" + Guid.NewGuid().ToString("N") + ".bin");
            var block = new byte[4 * 1024 * 1024];
            using (var rng = RandomNumberGenerator.Create()) rng.GetBytes(block);
            using var fs = new FileStream(path, FileMode.Create, FileAccess.Write);
            long remaining = sizeMB * 1_000_000L;
            while (remaining > 0)
            {
                int n = (int)Math.Min(block.Length, remaining);
                fs.Write(block, 0, n);
                remaining -= n;
            }
            return path;
        }

        /// <summary>A progress callback that redraws one line at most four times a second.</summary>
        private static ProgressCallback ProgressPrinter()
        {
            var clock = Stopwatch.StartNew();
            long last = -1000;
            var gate = new object();
            return (done, total) =>
            {
                lock (gate)
                {
                    if (clock.ElapsedMilliseconds - last < 250 && done < total) return;
                    last = clock.ElapsedMilliseconds;
                    Console.Write($"\r      {100.0 * done / total,6:F1}%  {done / 1e6,7:F1} / {total / 1e6:F1} MB");
                }
            };
        }

        private static async Task<int> Main()
        {
            var config = new FTPFastConfig
            {
                Host = Env("FTPFAST_HOST", "127.0.0.1"),
                Port = EnvInt("FTPFAST_PORT", 2121),
                Username = Env("FTPFAST_USER", "test"),
                Password = Env("FTPFAST_PASSWORD", "password"),
                InsecureSkipVerify = Environment.GetEnvironmentVariable("FTPFAST_INSECURE") != "0",
                Tls = Environment.GetEnvironmentVariable("FTPFAST_NO_TLS") != "1",
                PartSizeMiB = EnvInt("FTPFAST_PART_MIB", 16),
                UploadConcurrency = EnvInt("FTPFAST_CONCURRENCY", 16),
            };
            int sizeMB = EnvInt("FTPFAST_FILE_MB", 1000);

            Console.WriteLine("ftpfast upload comparison (.NET SDK)");
            Console.WriteLine($"server : {config.Host}:{config.Port} (user {config.Username}, TLS {config.Tls})");
            Console.WriteLine($"file   : {sizeMB} MB of random data");

            await using var ff = new FTPFast(config);
            string stamp = DateTimeOffset.UtcNow.ToUnixTimeSeconds().ToString();
            string remoteDir = Env("FTPFAST_REMOTE_DIR", "/uploads").TrimEnd('/');
            string remoteStream = $"{remoteDir}/ftpfast-example-{stamp}-stream.bin";
            string remoteMulti = $"{remoteDir}/ftpfast-example-{stamp}-multipart.bin";
            string? local = null;
            try
            {
                await ff.ConnectAsync();
                Console.WriteLine($"server supports multipart (X-MP): {await ff.SupportsMultipartAsync()}\n");
                local = MakeTestFile(sizeMB);

                Console.WriteLine("[1/2] single-stream upload (plain STOR, one connection)");
                var plain = await ff.UploadFileAsync(local, remoteStream, new TransferOptions { Multipart = false, OnProgress = ProgressPrinter() });
                Console.WriteLine($"\n      done in {plain.DurationMs / 1000.0:F1} s  ({plain.ThroughputMBps:F2} MB/s)\n");

                Console.WriteLine($"[2/2] multipart upload ({config.PartSizeMiB} MiB parts, up to {config.UploadConcurrency} parallel connections)");
                var multi = await ff.UploadFileAsync(local, remoteMulti, new TransferOptions { OnProgress = ProgressPrinter() });
                Console.WriteLine($"\n      done in {multi.DurationMs / 1000.0:F1} s  ({multi.ThroughputMBps:F2} MB/s), mode={multi.Mode}, {multi.Parts} parts\n");

                Console.WriteLine("---------------------------------------------------------------");
                Console.WriteLine($"single-stream : {plain.DurationMs / 1000.0,8:F1} s  {plain.ThroughputMBps,8:F2} MB/s");
                Console.WriteLine($"multipart     : {multi.DurationMs / 1000.0,8:F1} s  {multi.ThroughputMBps,8:F2} MB/s");
                if (multi.Mode != "multipart")
                {
                    Console.WriteLine("the server did not use multipart, so there is nothing to compare");
                    return 0;
                }
                long saved = plain.DurationMs - multi.DurationMs;
                if (saved > 0 && multi.DurationMs > 0)
                    Console.WriteLine($"multipart was {(double)plain.DurationMs / multi.DurationMs:F2}x faster: saved {saved / 1000.0:F1} s ({100.0 * saved / plain.DurationMs:F0}% less time)");
                else
                    Console.WriteLine($"multipart was not faster this time ({-saved / 1000.0:F1} s slower)");
                return 0;
            }
            catch (Exception e)
            {
                Console.Error.WriteLine("\nerror: " + e.Message);
                return 1;
            }
            finally
            {
                foreach (var r in new[] { remoteStream, remoteMulti })
                {
                    try { await ff.DeleteAsync(r); } catch (Exception) { /* best effort */ }
                }
                if (local != null) File.Delete(local);
            }
        }
    }
}
