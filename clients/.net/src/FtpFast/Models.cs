#nullable enable
using System;
using System.Collections.Generic;
using System.Runtime.Serialization;

namespace FtpFast
{
    /// <summary>One parsed line of a <c>LIST</c> response.</summary>
    public sealed class FileEntry
    {
        /// <summary>File or directory name (may contain spaces).</summary>
        public string Name { get; set; } = "";

        /// <summary>Size in bytes (<c>0</c> for directories if unreported).</summary>
        public long Size { get; set; }

        /// <summary><c>true</c> for directories.</summary>
        public bool IsDirectory { get; set; }

        /// <summary><c>true</c> for symbolic links.</summary>
        public bool IsSymlink { get; set; }

        /// <summary>Modification time (UTC), or <c>null</c> if it could not be parsed.</summary>
        public DateTime? ModifiedTime { get; set; }

        /// <summary>The 10 character mode string, for example <c>-rw-r--r--</c>.</summary>
        public string Permissions { get; set; } = "";

        /// <summary>The unparsed <c>LIST</c> line.</summary>
        public string Raw { get; set; } = "";
    }

    /// <summary>Summary of one completed transfer.</summary>
    public sealed class TransferResult
    {
        /// <summary><c>"upload"</c> or <c>"download"</c>.</summary>
        public string Direction { get; set; } = "";

        /// <summary>Local path (empty for in-memory transfers).</summary>
        public string LocalPath { get; set; } = "";

        /// <summary>Remote path.</summary>
        public string RemotePath { get; set; } = "";

        /// <summary>The server's multipart upload id (empty unless <see cref="Mode"/> is <c>"multipart"</c>).</summary>
        public string UploadId { get; set; } = "";

        /// <summary>Number of bytes moved.</summary>
        public long BytesTransferred { get; set; }

        /// <summary>Number of parts or ranges (<c>1</c> for single streams).</summary>
        public int Parts { get; set; }

        /// <summary><c>"multipart"</c>, <c>"range"</c> or <c>"stream"</c>.</summary>
        public string Mode { get; set; } = "";

        /// <summary>Wall-clock duration in milliseconds.</summary>
        public long DurationMs { get; set; }

        /// <summary>Average throughput in decimal megabytes per second.</summary>
        public double ThroughputMBps { get; set; }
    }

    /// <summary>One part of a server-side multipart upload.</summary>
    [DataContract]
    public sealed class PartInfo
    {
        /// <summary>1-based part number.</summary>
        [DataMember(Name = "part_number")] public int PartNumber { get; set; }

        /// <summary>Byte offset of the part within the file.</summary>
        [DataMember(Name = "offset")] public long Offset { get; set; }

        /// <summary>Size of the part in bytes.</summary>
        [DataMember(Name = "size")] public long Size { get; set; }

        /// <summary><c>sha256:&lt;hex&gt;</c> digest of the part as stored by the server.</summary>
        [DataMember(Name = "digest")] public string Digest { get; set; } = "";

        /// <summary>Whether the part has been stored.</summary>
        [DataMember(Name = "uploaded")] public bool Uploaded { get; set; }
    }

    /// <summary>The server's view of an in-flight multipart upload (<c>SITE MPSTATUS</c>).</summary>
    [DataContract]
    public sealed class MultipartStatus
    {
        /// <summary>The server's upload id.</summary>
        [DataMember(Name = "upload_id")] public string UploadId { get; set; } = "";

        /// <summary>The remote path of the upload.</summary>
        [DataMember(Name = "remote_path")] public string RemotePath { get; set; } = "";

        /// <summary>Total size of the file in bytes.</summary>
        [DataMember(Name = "total_size")] public long TotalSize { get; set; }

        /// <summary>Part size in bytes.</summary>
        [DataMember(Name = "part_size")] public long PartSize { get; set; }

        /// <summary>Numbers of the parts the server holds.</summary>
        [DataMember(Name = "completed_parts")] public List<int> CompletedParts { get; set; } = new List<int>();

        /// <summary>Length of the contiguous prefix the server holds.</summary>
        [DataMember(Name = "contiguous_offset")] public long ContiguousOffset { get; set; }

        /// <summary>Every part with its digest.</summary>
        [DataMember(Name = "parts")] public List<PartInfo> Parts { get; set; } = new List<PartInfo>();
    }
}
