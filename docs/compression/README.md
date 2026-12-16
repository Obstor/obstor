# Compression Guide

Obstor can compress objects as they are uploaded. Compression is off by default.
It applies to new objects only; stored objects are never rewritten.

## Enable

```bash
export OBSTOR_COMPRESS_ENABLE=on
export OBSTOR_COMPRESS_ALGORITHM=zstd   # or s2, the default
```

Restart the server after changing these.

| Algorithm | Use it when |
| --- | --- |
| `s2` | Upload throughput matters more than disk usage. |
| `zstd` | Disk usage matters more, for example database dumps, VM images, and other backups. |

Both are streaming compressors from [`klauspost/compress`](https://github.com/klauspost/compress).
The algorithm is recorded per object, so changing it later leaves existing objects readable.

## Per-bucket override

Each bucket can override the server setting: `Server default`, `Off`, `S2`, `Zstandard`,
or `Deduplicate` (see [Incremental backups](#incremental-backups)).
Set it in the console under Bucket settings, Compression. It needs `admin:ConfigUpdate`.
A bucket override works even when `OBSTOR_COMPRESS_ENABLE` is off.

## What gets compressed

Every upload is eligible unless one of these applies:

- The first 64 KiB of the body shrinks by less than 10%. The object is stored as sent,
  so encrypted or already compressed backups (restic, kopia, borg, `.zst` archives) cost no CPU
  and keep fast range reads.
- The name or content type is on the exclusion list below.
- The request is encrypted (SSE) and `OBSTOR_COMPRESS_ALLOW_ENCRYPTION` is not `on`.

Multipart uploads are not sampled. The decision is made when the upload starts,
from the name and content type alone.

To compress only some objects, set an include list. An object must then match one of them:

```bash
export OBSTOR_COMPRESS_EXTENSIONS=".sql,.log,.tar"
export OBSTOR_COMPRESS_MIME_TYPES="text/*,application/json"
```

Always excluded:

- Extensions: `.gz` `.bz2` `.rar` `.zip` `.7z` `.xz` `.mp4` `.mkv` `.mov` `.jpg` `.png` `.gif`
- Content types: `video/*` `audio/*` `application/zip` `application/x-gzip`
  `application/x-zip-compressed` `application/x-compress` `application/x-spoon`

## Behavior clients see

- `Content-Length` and range requests refer to the original bytes.
- The ETag of a single-part upload is the MD5 of the original bytes, so clients that
  verify uploads by MD5 (rclone, s3cmd) keep working.
- A range read of a compressed object decompresses from the start of the part that holds
  the range. Tools that do many small range reads on large objects are faster with compression off
  for that bucket.

## Compression and encryption

Compression is disabled for encrypted requests by default, because the compressed size
can reveal information about the content (see [CRIME](https://en.wikipedia.org/wiki/CRIME)).
To allow the combination:

```bash
export OBSTOR_COMPRESS_ALLOW_ENCRYPTION=on
```

## Incremental backups

A plain bucket stores each object whole, so a full backup uploaded every night costs its full
size every night. There are two ways to pay only for what changed.

### Deduplicated buckets

Set a bucket's compression to `Deduplicate` (console: Bucket settings, Compression).
Use it for backups that arrive raw: database dumps, tar archives, uncompressed disk images.

How it works:

- Each upload is cut into chunks of about 1.25 MiB (256 KiB to 4 MiB). Cut points depend on the
  content, so inserting or deleting bytes changes only the chunks around the edit.
- A chunk is named by its SHA-256 and stored once per bucket, compressed with Zstandard when that
  saves 10% or more. The object itself becomes a list of chunk names.
- `GET`, range requests, `Content-Length`, multipart uploads, and copies behave as for any object.
  The ETag of a single-part upload is the MD5 of the original bytes.
- Chunks that no object refers to are removed by a daily sweep once they are 72 hours old.
  Deleting an object therefore frees its space about 3 days later.
  The sweep does not run while any drive is offline or healing.

Limits to know before turning it on:

- **It does nothing for data that is already compressed or encrypted** by the backup tool
  (restic, kopia, borg, `pg_dump -Fc`, `.tar.gz`, compressed qcow2). Those bytes change everywhere
  when the source changes a little. Upload raw, or use `gzip --rsyncable` / `zstd --rsyncable`.
- **Chunks are not encrypted by SSE.** An upload that asks for server-side encryption into a
  deduplicated bucket is stored whole, without deduplication.
- **Chunks are shared within one bucket only**, never across buckets.
- **Multipart part boundaries are cut points too.** When bytes are inserted early in a file, every
  later part starts at a different place and the chunk at each part edge is stored again.
  With 8 MiB parts that is roughly a third of the file; with 64 MiB parts, a few percent.
  Raise the part size for dump-style backups (`aws configure set default.s3.multipart_chunksize 64MB`,
  `rclone --s3-chunk-size 64M`). In-place changes, as in disk images, are not affected.
- Bucket usage and quotas count the original size of every object, as in any bucket. Space saved by
  deduplication shows only in total drive usage.
- Chunks do not follow the bucket's replication policy; they use the server default.
- Lifecycle transition to a remote tier is not supported for deduplicated objects.
- Not available in backend (NAS, S3, SFTP) mode.

Turning deduplication off later leaves existing objects readable; their chunks stay until the
objects are deleted.

### Deduplicating backup tools

restic, kopia, borg (via rclone), and Duplicacy chunk, deduplicate, compress, and encrypt on the
client and upload only new chunks. Point them at a plain bucket with compression off.
Use this when the data must be encrypted before it leaves the client.

`rclone sync` and `aws s3 sync` upload only files whose size or modification time changed.

### Conditional writes

`PutObject` and `CompleteMultipartUpload` accept `If-None-Match: *`. The write succeeds only
if no object exists at the key, otherwise the server answers `412 PreconditionFailed` before
reading the body. Content-addressed backup tools can use this to upload a chunk at most once
and to take repository locks without a race.

```bash
aws s3api put-object --bucket backups --key chunks/ab12 --body chunk --if-none-match '*'
```

Other `If-None-Match` values on writes, and conditional writes in backend (NAS, S3, SFTP) mode,
return `501 NotImplemented`.

## Notes

- Backend modes (NAS, S3, SFTP) do not compress.
- To check the result, upload an object and compare its size in the data directory with `Content-Length`.
