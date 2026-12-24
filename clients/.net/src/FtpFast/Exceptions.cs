#nullable enable
using System;

namespace FtpFast
{
    /// <summary>
    /// Base class of every exception thrown by the SDK, so callers can catch broadly or narrowly.
    /// Cancellation is reported with the standard <see cref="OperationCanceledException"/>.
    /// </summary>
    public class FTPFastException : Exception
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastException(string message) : base(message) { }

        /// <summary>Creates the exception with an inner exception.</summary>
        public FTPFastException(string message, Exception? inner) : base(message, inner) { }
    }

    /// <summary>The <see cref="FTPFastConfig"/> is invalid (bad port, unknown TLS version, unreadable password file).</summary>
    public sealed class FTPFastConfigException : FTPFastException
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastConfigException(string message, Exception? inner = null) : base(message, inner) { }
    }

    /// <summary><c>USER</c>/<c>PASS</c> was rejected by the server.</summary>
    public sealed class FTPFastAuthenticationException : FTPFastException
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastAuthenticationException(string message) : base(message) { }
    }

    /// <summary><c>AUTH TLS</c> was rejected or the TLS handshake / certificate verification failed.</summary>
    public sealed class FTPFastTlsException : FTPFastException
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastTlsException(string message, Exception? inner = null) : base(message, inner) { }
    }

    /// <summary>The server answered with an unexpected FTP reply.</summary>
    public class FTPFastReplyException : FTPFastException
    {
        /// <summary>The three digit FTP reply code.</summary>
        public int Code { get; }

        /// <summary>The reply text sent by the server.</summary>
        public string ReplyMessage { get; }

        /// <summary>Creates the exception.</summary>
        public FTPFastReplyException(int code, string message) : base($"ftp {code}: {message}")
        {
            Code = code;
            ReplyMessage = message;
        }
    }

    /// <summary>A <c>550</c> reply: the file does not exist or access was denied. A subtype of <see cref="FTPFastReplyException"/>.</summary>
    public sealed class FTPFastNotFoundException : FTPFastReplyException
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastNotFoundException(int code, string message) : base(code, message) { }
    }

    /// <summary><c>SITE MPABORT</c> found no active multipart upload (<c>450</c>).</summary>
    public sealed class FTPFastNoUploadException : FTPFastException
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastNoUploadException(string message) : base(message) { }
    }

    /// <summary>A multipart-only operation was attempted against a server that does not advertise <c>X-MP</c>.</summary>
    public sealed class FTPFastUnsupportedException : FTPFastException
    {
        /// <summary>Creates the exception.</summary>
        public FTPFastUnsupportedException(string message) : base(message) { }
    }

    internal static class Errors
    {
        /// <summary>Builds the most specific reply exception for a reply code.</summary>
        internal static FTPFastReplyException Reply(int code, string message)
        {
            var text = message;
            if (!text.Contains("\n") && text.Length >= 4 && char.IsDigit(text[0]) && char.IsDigit(text[1]) && char.IsDigit(text[2])
                && (text[3] == ' ' || text[3] == '-'))
                text = text.Substring(4);
            text = text.Trim();
            return code == 550 ? new FTPFastNotFoundException(code, text) : new FTPFastReplyException(code, text);
        }

        /// <summary>Errors that must never be retried.</summary>
        internal static bool IsPermanent(Exception e) =>
            e is FTPFastAuthenticationException || e is FTPFastTlsException || e is OperationCanceledException;

        /// <summary>Maps any exception to the SDK's public exception contract.</summary>
        internal static Exception Normalize(Exception e, System.Threading.CancellationToken ct)
        {
            if (e is OperationCanceledException) return e;
            if (ct.IsCancellationRequested) return new OperationCanceledException("operation aborted", e, ct);
            if (e is FTPFastException) return e;
            if (e is AggregateException ae && ae.InnerExceptions.Count == 1) return Normalize(ae.InnerException!, ct);
            return new FTPFastException(e.Message, e);
        }
    }
}
