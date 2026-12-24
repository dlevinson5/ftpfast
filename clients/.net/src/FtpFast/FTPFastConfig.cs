#nullable enable
using System;
using System.IO;

namespace FtpFast
{
    /// <summary>
    /// Receives cumulative transfer progress.
    /// </summary>
    /// <param name="done">Bytes transferred so far (never decreases).</param>
    /// <param name="total">Size of the transfer in bytes, or <c>-1</c> when unknown.</param>
    public delegate void ProgressCallback(long done, long total);

    /// <summary>
    /// Every setting of the ftpfast client. All properties have the default shown and each corresponds to an
    /// option of the <c>ftpfast</c> command line client.
    /// </summary>
    public sealed class FTPFastConfig
    {
        /// <summary>Minimum and maximum multipart part size in MiB.</summary>
        public const int MinPartSizeMiB = 5, MaxPartSizeMiB = 5120;

        /// <summary>Server host name or IP address. Default <c>"127.0.0.1"</c>.</summary>
        public string Host { get; set; } = "127.0.0.1";

        /// <summary>Control connection port (1..65535). Default <c>2121</c>.</summary>
        public int Port { get; set; } = 2121;

        /// <summary>Login name. Default empty.</summary>
        public string Username { get; set; } = "";

        /// <summary>
        /// Login password. When empty, <see cref="PasswordFile"/> is read, and then the
        /// <c>FTPFAST_PASSWORD</c> environment variable.
        /// </summary>
        public string Password { get; set; } = "";

        /// <summary>Path of a file that holds the password (trailing newline trimmed).</summary>
        public string PasswordFile { get; set; } = "";

        /// <summary>Use explicit FTPS (<c>AUTH TLS</c>, <c>PBSZ 0</c>, <c>PROT P</c>). Default <c>true</c>.</summary>
        public bool Tls { get; set; } = true;

        /// <summary>Minimum TLS version, <c>"1.2"</c> (default) or <c>"1.3"</c>.</summary>
        public string TlsMinVersion { get; set; } = "1.2";

        /// <summary>Skip TLS certificate verification (self-signed test servers). Default <c>false</c>.</summary>
        public bool InsecureSkipVerify { get; set; }

        /// <summary>Multipart part size in MiB, clamped to 5..5120. Default <c>16</c>.</summary>
        public int PartSizeMiB { get; set; } = 16;

        /// <summary>Number of parallel part uploads. Default <c>16</c>.</summary>
        public int UploadConcurrency { get; set; } = 16;

        /// <summary>Number of parallel range downloads. Default <c>16</c>.</summary>
        public int DownloadConcurrency { get; set; } = 16;

        /// <summary>Force plain single-stream <c>STOR</c>/<c>RETR</c> in both directions. Default <c>false</c>.</summary>
        public bool DisableMultipart { get; set; }

        /// <summary>Allow uploads to use the <c>X-MP</c> verbs when the server advertises them. Default <c>true</c>.</summary>
        public bool UseXmpExtensions { get; set; } = true;

        /// <summary>Connect, TLS handshake and per-command reply timeout in milliseconds. Default <c>30000</c>.</summary>
        public int TimeoutMs { get; set; } = 30000;

        /// <summary>Called as transfers progress. A per-call <see cref="TransferOptions.OnProgress"/> overrides it.</summary>
        public ProgressCallback? OnProgress { get; set; }

        /// <summary>Returns a configuration populated with the default settings.</summary>
        public static FTPFastConfig Default() => new FTPFastConfig();

        /// <summary>Returns a validated, normalised copy; the original is not modified.</summary>
        /// <exception cref="FTPFastConfigException">The configuration is invalid.</exception>
        internal FTPFastConfig Resolve()
        {
            var c = (FTPFastConfig)MemberwiseClone();
            if (string.IsNullOrEmpty(c.Host)) c.Host = "127.0.0.1";
            if (c.Port == 0) c.Port = 2121;
            if (c.Port < 1 || c.Port > 65535) throw new FTPFastConfigException($"invalid port {c.Port}");
            var ver = string.IsNullOrWhiteSpace(c.TlsMinVersion) ? "1.2" : c.TlsMinVersion.Trim();
            if (ver != "1.2" && ver != "1.3")
                throw new FTPFastConfigException($"unsupported TlsMinVersion \"{c.TlsMinVersion}\" (use \"1.2\" or \"1.3\")");
            c.TlsMinVersion = ver;
            if (c.PartSizeMiB <= 0) c.PartSizeMiB = 16;
            c.PartSizeMiB = Math.Min(MaxPartSizeMiB, Math.Max(MinPartSizeMiB, c.PartSizeMiB));
            if (c.UploadConcurrency <= 0) c.UploadConcurrency = 16;
            if (c.DownloadConcurrency <= 0) c.DownloadConcurrency = 16;
            if (c.TimeoutMs <= 0) c.TimeoutMs = 30000;
            c.Username ??= "";
            c.Password ??= "";
            c.PasswordFile ??= "";
            if (c.Password.Length == 0 && c.PasswordFile.Length > 0)
            {
                try
                {
                    c.Password = File.ReadAllText(c.PasswordFile).TrimEnd('\r', '\n');
                }
                catch (Exception e)
                {
                    throw new FTPFastConfigException("cannot read PasswordFile: " + e.Message, e);
                }
            }
            if (c.Password.Length == 0) c.Password = Environment.GetEnvironmentVariable("FTPFAST_PASSWORD") ?? "";
            return c;
        }

        internal long PartSizeBytes => (long)PartSizeMiB * 1024 * 1024;
    }

    /// <summary>Optional per-call overrides for transfer methods. Pass <c>null</c> to use the controller configuration.</summary>
    public sealed class TransferOptions
    {
        /// <summary>
        /// <c>false</c> forces single-stream transfer for this call. <c>null</c> (or <c>true</c>) follows the
        /// controller configuration; multipart can never be forced on a server without <c>X-MP</c>.
        /// </summary>
        public bool? Multipart { get; set; }

        /// <summary>Overrides <see cref="FTPFastConfig.OnProgress"/> for this call.</summary>
        public ProgressCallback? OnProgress { get; set; }
    }
}
