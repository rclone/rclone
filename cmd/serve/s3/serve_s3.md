`serve s3` implements a basic s3 server that serves a remote via s3.
This can be viewed with an s3 client, or you can make an [s3 type
remote](/s3/) to read and write to it with rclone.

`serve s3` is considered **Experimental** so use with care.

S3 server supports Signature Version 4 authentication. Just use
`--auth-key accessKey,secretKey` and set the `Authorization`
header correctly in the request. (See the [AWS
docs](https://docs.aws.amazon.com/general/latest/gr/signature-version-4.html)).

`--auth-key` can be repeated for multiple auth pairs. If
`--auth-key` is not provided then `serve s3` will allow anonymous
access.

Alternatively `--auth-proxy` can be used to look up the secret for each
access key ID and choose the backend it maps to (see [Auth
Proxy](#auth-proxy) below). When an auth proxy is in use `--auth-key`
is ignored and every request must be signed with the secret the proxy
returns for its access key ID. Each access key ID is a separate user,
whose multipart uploads and object metadata are private to it, even if
the proxy maps several access key IDs to the same backend.

As on AWS, every `x-amz-*` header in an authenticated request must be
in its signed headers list; a request with an unsigned `x-amz-*`
header is refused with `AccessDenied`. S3 clients sign these headers
as a matter of course, but a header added after signing (for example
by a proxy in front of the server, or `x-amz-meta-*` headers sent
with a presigned URL which only signs the host) is refused.

Like all rclone flags `--auth-key` can be set via environment
variables, in this case `RCLONE_AUTH_KEY`. Since this flag can be
repeated, the input to `RCLONE_AUTH_KEY` is CSV encoded. Because the
`accessKey,secretKey` has a comma in, this means it needs to be in
quotes.

```console
export RCLONE_AUTH_KEY='"user,pass"'
rclone serve s3 ...
```

Or to supply multiple identities:

```console
export RCLONE_AUTH_KEY='"user1,pass1","user2,pass2"'
rclone serve s3 ...
```

Setting this variable without quotes will produce an error.

Please note that some clients may require HTTPS endpoints. See [the
SSL docs](#tls-ssl) for more information.

This command uses the [VFS directory cache](#vfs-virtual-file-system).
All the functionality will work with `--vfs-cache-mode off`. Using
`--vfs-cache-mode full` (or `writes`) can be used to cache objects
locally to improve performance.

Use `--force-path-style=false` if you want to use the bucket name as a
part of the hostname (such as mybucket.local)

Use `--etag-hash` if you want to change the hash uses for the `ETag`.
Note that using anything other than `MD5` (the default) is likely to
cause problems for S3 clients which rely on the Etag being the MD5.
Use `--etag-hash auto` to use the best hash the backend supports - with
`--auth-proxy` that of each user's backend.

The `ETag` of an object made by a multipart upload is its hash, like
any other object, rather than the `-N` suffixed `ETag` AWS S3 gives
these. If the remote doesn't have the MD5 of objects, `HeadObject`
and listings only return the MD5 of objects uploaded through `serve
s3` while the object's metadata is kept (see below).

### Quickstart

For a simple set up, to serve `remote:path` over s3, run the server
like this:

```console
rclone serve s3 --auth-key ACCESS_KEY_ID,SECRET_ACCESS_KEY remote:path
```

For example, to use a simple folder in the filesystem, run the server
with a command like this:

```console
rclone serve s3 --auth-key ACCESS_KEY_ID,SECRET_ACCESS_KEY local:/path/to/folder
```

The `rclone.conf` for the server could look like this:

```ini
[local]
type = local
```

The `local` configuration is optional though. If you run the server with a
`remote:path` like `/path/to/folder` (without the `local:` prefix and without an
`rclone.conf` file), rclone will fall back to a default configuration, which
will be visible as a warning in the logs. But it will run nonetheless.

This will be compatible with an rclone (client) remote configuration which
is defined like this:

```ini
[serves3]
type = s3
provider = Rclone
endpoint = http://127.0.0.1:8080/
access_key_id = ACCESS_KEY_ID
secret_access_key = SECRET_ACCESS_KEY
```

### Object uploads (PUT)

A `PutObject` upload only ever changes the object at its key atomically, on
success, a failed or interrupted PUT neither removes nor overwrites the
object already stored at the key, and never leaves a partial object visible
at it.

With `--vfs-cache-mode off`, a single PUT with a known object size (for
example, from `Content-Length`) can stream to a remote that requires the
size up front. If the size is unknown, rclone must buffer the body for
such a remote. Small objects fit in memory and larger ones are spooled
to local disk.

Remotes that upload atomically (e.g. object stores such as `s3`) are streamed
straight to the destination. On remotes where a partial upload would
otherwise be visible (e.g. `local`), and whenever `--vfs-cache-mode` is
`writes` or above, the upload is written to a temporary object that is
renamed into place on success; these remotes need to support a server-side
move or copy for this (nearly all do - without move or copy the upload is
written directly and a failed PUT may leave a partial object at the key). If
`serve s3` is killed part-way through an upload the temporary object (named
with a leading `.rclone_temp_put_`) may be left behind; it is hidden from
S3 listings but must be removed manually.

### Multipart uploads

Multipart uploads are written, in part-number order, to a temporary
object which is renamed into place, server-side, on completion, so the
upload is atomic. The object at the key only ever changes on a
successful completion. A failed or aborted upload never affects any
object already stored under that name and a partly-uploaded object
never becomes visible under it.

With the default `--vfs-cache-mode off` `serve s3` **streams** each
multipart upload, in part-number order, into a single streaming upload
to the underlying remote, so the whole file is never buffered in
memory: only parts which arrive out of order are buffered, within the
limits described below. The remote then performs its own internal upload (for example its own multipart
upload, still with bounded memory). Remotes that don't support
streaming uploads (those that must know the file size before the
upload starts, such as `onedrive`, `pcloud`, `jottacloud`, `mailru`,
`opendrive`, `putio`, `protondrive` and `zoho`) have the parts spooled
to a temporary file on **local disk** instead, and uploaded with the
size then known on completion, so they need local disk space for the
largest objects in flight rather than memory.

With `--vfs-cache-mode writes` (or `full`) the parts are written to a
temporary file in the VFS cache and uploaded by the VFS write-back -
see [Multipart uploads and the VFS
cache](#multipart-uploads-and-the-vfs-cache) below.

The rename into place needs the remote to support a server-side move
or copy, which nearly all do. It is a cheap rename on most remotes,
but on object stores without a real rename (such as `s3` itself) the
move is performed as a server-side copy and delete of the whole
object, which can take time and API calls for large objects.
Concurrent multipart uploads of the same key (which S3 permits) are
safe. Each writes its own temporary object and the last to complete
wins.

On the few remotes that support neither server side move nor copy, the
parts are written straight to the destination object instead and never
buffered in memory. This is at some cost in atomicity - the incomplete
object is visible under its final name while the upload is in flight,
as it also is for a plain object PUT on such remotes, and concurrent
multipart uploads of the same key write to the same object and can
interleave. A failed or aborted upload still leaves any pre-existing
object untouched provided the remote uploads atomically and the VFS
cache is off; on a remote where partial uploads are visible it may
leave partial data at the key (like a plain PUT there), and with
`--vfs-cache-mode writes` (or `full`) a write to the cache cannot be
abandoned, so an aborted upload's partial data is written back to the
remote as if it had completed.

**Features**

- The whole object is never buffered in memory; only parts arriving out
  of order are, within fixed limits, whatever the upload size.
- Parts can be any size. Clients that don't produce uniform-sized parts
  work fine - for example PostgreSQL backup tools such as **pgBarman**
  and **pgBackRest**, which flush an upload buffer once it grows past
  the chunk size, so each part is the chunk size plus a variable
  overshoot.
- Works through `crypt` for any part size, since the object is encrypted
  as one continuous stream.
- The destination object only ever changes atomically, on completion: an
  aborted or failed upload leaves any pre-existing object of the same
  name untouched, and a partly-uploaded object never becomes visible
  (except on the few remotes with no server-side move or copy, as
  above).
- Multipart uploads go through the VFS like any other upload, so they
  show in rclone's transfer stats and obey `--bwlimit`.
- Backend-agnostic - it only needs the remote to support a server-side
  move or copy for the rename into place, which nearly all do; a remote
  without streaming upload support spools to local disk as above.

**Limitations**

- Parts must arrive in ascending, contiguous part-number order (1, 2, 3,
  ...). The part the stream needs next is written straight through as it
  arrives, so it is never buffered, whatever its size. Parts the client
  uploads concurrently or out of order are buffered until their turn.
  The memory used for this buffering is capped, per upload, by
  `--multipart-streaming-buffer-limit` (default `256M`, `0` for no
  limit), and across all the uploads of each user (each access key) by
  `--multipart-streaming-buffer-total` (default `1G`, `0` for no
  limit), counting each buffered part in the
  whole 1 MiB memory pages it occupies: a part that would take the
  buffer over either limit is stalled until the stream drains (or, if it
  is bigger than the limits, until it is the next part), so a client
  that uploads faster than the remote can accept sees backpressure
  rather than unbounded server memory use. A stalled part holds its HTTP
  request open, and one stalled for more than a minute is failed with a
  `SlowDown` error, which S3 clients retry. Clients whose upload
  concurrency times part size exceeds the limits will see these stalls
  and retries when the remote is slower than the client. Non-contiguous
  part numbers are rejected on completion. Configure the client to
  upload in part order, ideally with low concurrency, for the lowest
  memory use.
- A part uploaded again before completion - typically a client retrying
  after a timeout - is accepted: if the earlier copy is still buffered
  it is replaced, and if it has already been streamed an identical
  re-upload is a no-op (a re-upload which arrives while the part is
  being streamed waits for it to finish first). If a part fails part way
  through being streamed
  (for example the client's connection drops) the client's retry of it
  carries on where it stopped, provided it has the same content. What
  isn't possible is replacing a part that has already been streamed,
  in whole or in part, with *different* content - that is rejected. A
  part which arrives in full but is then rejected, for example because
  it doesn't match the `Content-MD5` the client declared, has already
  been streamed, so the whole upload is failed and the client must
  start it again. So is a failure in the stream to the remote itself. (The remote's own upload
  still retries its internal chunks.)
- A `CompleteMultipartUpload` which fails because the parts it lists
  don't match those uploaded, or there is a gap in the part numbers,
  leaves the upload open, as on S3, so the client can upload any
  missing parts and complete it again. If writing the completed object
  to the remote fails, the upload is failed and must be started again.
- Parts are serialised into one stream, so ingest from the client is
  effectively single-threaded. When streaming, the remote's own upload
  runs concurrently with the parts arriving; with the local disk spool
  or the VFS cache the upload to the remote only starts on completion.
- If `serve s3` is killed part-way through an upload the temporary
  object (named with a leading `.rclone_temp_multipart_`) may be left
  behind; it is hidden from S3 listings but must be removed manually.

#### Multipart uploads and the VFS cache

With `--vfs-cache-mode writes` (or `full`) multipart uploads do not
stream to the remote at all. The parts are written, in part-number
order, to a temporary file in the VFS cache. On completion the file is
renamed into place and uploaded by the VFS write-back, exactly like a
plain object PUT. This needs no streaming upload support from the
remote. The rename normally happens in the cache before the upload has
started, but the VFS requires the remote to support a server-side move
or copy to rename files at all (and uses one if the temporary file has
already been written back, e.g. with `--vfs-write-back 0`). On remotes
without either, the parts are written to the cache directly under the
final key instead: the upload still never touches memory, but it loses
its atomicity - the in-flight upload is visible at the key, and an
aborted upload cannot be abandoned once in the cache, so its partial
data is written back to the remote as if it were a completed object.

Remotes that benefit from `--vfs-cache-mode writes`:

- **Remotes over slow or unreliable links.** A failure in a streamed
  upload aborts the whole multipart upload and the client must start
  again from the first part; a failed write-back upload is retried by
  the VFS (see `--vfs-cache-max-age` and friends) without the client
  being involved. Ingest from the client also runs at local disk speed
  rather than being throttled to the remote's pace.
- **Workloads that read back or overwrite what they just wrote.** The
  completed object stays in the cache, so subsequent `GET`/`HEAD`
  requests are served locally, and plain PUTs and multipart uploads to
  the same key go through the same cache entry so the last write wins
  regardless of upload style.

The trade-offs of the VFS cache:

- The whole object lands on local disk, so the cache (`--cache-dir`)
  needs space for the largest objects in flight; `--vfs-cache-max-size`
  cannot evict files which are still being uploaded.
- The `200 OK` for `CompleteMultipartUpload` means the data is safely
  in the **local cache**, not yet on the remote - the same durability
  the cache gives plain PUTs. If an acknowledgement must mean the data
  has reached the remote (for example WAL archiving), use the default
  `--vfs-cache-mode off`.
- The upload to the remote only starts on completion, rather than
  overlapping with the parts arriving, so the data reaches the remote
  later than with streaming.
- If `serve s3` is killed part-way through an upload, the temporary
  file survives in the cache and the VFS cache recovery uploads it to
  the remote on restart as a temporary object (named with a leading
  `.rclone_temp_multipart_`); as with the streaming path, it is
  hidden from S3 listings but must be removed manually.

#### Cleaning up temporary objects

If `serve s3` is killed part-way through an upload it can leave a
temporary object behind, named with a leading `.rclone_temp_`. This
whole prefix is reserved: any object whose name (the last
`/`-separated segment of its key) starts with `.rclone_temp_` is
hidden from S3 listings, so don't give real objects such names - an
existing object with such a name disappears from listings (though it
stays accessible directly by its key: only listings hide reserved
names, `GET`, `HEAD` and `DELETE` of the exact key still work). A
temporary object never holds acknowledged data - uploads whose
temporary object survived were never confirmed to the client - so old
ones are safe to delete:

    rclone delete --min-age 24h --include ".rclone_temp_*" remote:path

The `--min-age` protects uploads which are still in progress: make sure
it is longer than your longest upload, especially if several `serve s3`
instances share the same remote.

rclone v1.75 named its temporary multipart objects
`.rclone_multipart_upload_*`; leftovers from an older server are also
hidden from listings and can be cleaned up the same way.

#### Abandoned uploads

A client which starts a multipart upload and vanishes without either
completing or aborting it would otherwise hold on to its resources
forever.

An incomplete multipart upload which has had no activity for
`--multipart-expiry` (default `24h`) is therefore aborted and cleaned
up, exactly as if the client had called `AbortMultipartUpload`, and a
`NOTICE` is logged.

An upload with a part still being received is never expired, however
slowly the part is arriving, and each completed part restarts the
clock, so the expiry only needs to outlast the client's pauses
*between* parts, not the whole upload.

Late operations on an expired upload fail with `NoSuchUpload`, as they
do on real S3 when a lifecycle rule has aborted the upload. Set
`--multipart-expiry 0` to keep incomplete uploads forever - but note
that abandoned uploads are then never cleaned up and go on counting
towards `--multipart-max-uploads` below, so enough of them will stop
the user starting any new multipart upload until the server is
restarted.

Each multipart upload in progress holds server resources - for example
the buffers the remote's own upload uses once the first part has
arrived - so each user (each access key) can have no more than
`--multipart-max-uploads` (default `1000`, `0` for no limit) in
progress at once. Starting another fails with a `SlowDown` error,
which S3 clients retry, and a one-off `NOTICE` is logged.

#### Disabling streaming

If you pass `--disable-multipart-streaming`, multipart uploads are
instead **buffered in memory** by the underlying S3 library: every
part is held in memory and the whole object is written out in one go
when the upload completes. This removes the in-order/contiguous-part
restriction above, so parts can be uploaded in any order, but **memory
use grows with the size of the upload**, so it is only suitable for
small objects. A one-off `NOTICE` is logged the first time this
happens. This flag is the only thing that makes multipart uploads
buffer in memory - it is never done because of missing remote
capabilities. The limits on multipart uploads above
(`--multipart-streaming-buffer-limit`,
`--multipart-streaming-buffer-total` and `--multipart-max-uploads`) do
not apply to uploads buffered in memory, so don't use this flag if the
server is open to clients you don't trust. Consider
`--vfs-cache-mode writes` instead, which buffers the upload in the VFS
cache on disk and takes precedence over
`--disable-multipart-streaming`.

### Memory use

`serve s3` never buffers whole objects in memory (except with
`--disable-multipart-streaming`, above), and limits the memory each
kind of request can use, so that a client, even a hostile one, can't
make it use unbounded memory.

- **Object data.** `PutObject` bodies and multipart parts arriving in
  order are streamed straight through to the remote. Parts arriving out
  of order are buffered, up to `--multipart-streaming-buffer-limit`
  per upload and `--multipart-streaming-buffer-total` per user.
- **Uploads in progress.** Each user can have at most
  `--multipart-max-uploads` multipart uploads in progress. An upload
  holds little memory until its
  first part arrives. After that, with `--vfs-cache-mode off`, it holds
  a `--streaming-upload-cutoff` sized buffer plus whatever the remote's
  own upload buffers, which for many remotes is up to their chunk size
  times their upload concurrency (for example `--s3-chunk-size` times
  `--s3-upload-concurrency`). Plain `PutObject` uploads use the same
  while they are in progress.
- **Metadata.** The metadata of at most `--metadata-max-objects`
  objects of each user is kept, each limited to 2 KB.
- **Request bodies.** The XML bodies of requests such as
  `CompleteMultipartUpload` and `DeleteObjects` are limited to 10 MiB,
  and `DeleteObjects` to 1000 keys. A browser form (`POST`) upload
  holds at most 1 MiB in memory, spooling the rest to a temporary file,
  and is limited to 5 GB.
- **Listings.** Each page of a `ListObjects` listing reads only the
  directories needed to fill it, and returns at most 1000 keys.
  Directory listings are cached by the [VFS directory
  cache](#vfs-directory-cache).

The largest of these is usually the remote's upload buffers, which can
be up to `--multipart-max-uploads` times the buffers of one upload for
each user if clients start many uploads and send part of each. The
limits apply to each user separately, so that one user can't stop
others uploading, which means the memory use grows with the number of
users. To limit it, lower
`--multipart-max-uploads`, the remote's chunk size or upload
concurrency, or set `--max-buffer-memory` to limit the memory used by
the buffers of all uploads to remotes which use rclone's buffer pool
(including `s3`, `azureblob` and `b2`). Buffered multipart parts come
from the same pool, so if you set `--max-buffer-memory` make it
comfortably bigger than `--multipart-streaming-buffer-total` times the
number of users uploading at once, otherwise
buffered parts can use up all the memory the remote needs to upload the
parts which would free them.

The number of connections is not limited, so if the server is open to
clients you don't trust, use `--auth-key` or `--auth-proxy` and
consider putting it behind a reverse proxy which limits connections.

### Design goals

These goals explain many of the limitations below.

- **Objects are plain files on the remote.** A bucket is a directory
  in the root and a key is a path in it, so the remote stays usable by
  other tools, such as `rclone mount` or `rclone sync`. So keys must
  be paths (see [Object names](#object-names)).
- **No database.** `serve s3` stores nothing but the objects. What the
  remote can't hold, such as user metadata, tags, the MD5 `ETag` of an
  object on a remote without MD5 and the directory markers put, is
  kept in memory as a best effort, and lost on restart.
- **Works with any rclone remote.** What `serve s3` can do depends on
  what the remote supports, such as the hashes used for `ETag`s and
  modification times, rather than needing a particular backend.
- **Bounded memory.** Uploads, including multipart uploads, are
  streamed to the remote and the memory each request can use is
  limited (see [Memory use](#memory-use)). Nothing is written to local
  disk unless the VFS cache is used or the remote can't stream uploads
  (see [Multipart uploads](#multipart-uploads)).
- **Refuse rather than ignore.** Unsupported features are refused, or
  answered as S3 answers when the feature isn't configured, so a
  client is never told something was done which wasn't (see
  [Compatibility](#compatibility)).
- **A storage gateway, not a full S3.** `serve s3` implements the parts
  of the S3 API clients use to store and fetch objects. Versioning,
  ACLs, bucket policies, lifecycle rules and the like are out of scope.
- **Compatible with rclone's s3 backend.** This includes its directory
  markers, which the tests check.

### Bugs

For a current list of `serve s3` bugs see the [serve
s3](https://github.com/rclone/rclone/labels/serve%20s3) bug category
on GitHub.

### Limitations

`serve s3` will treat all directories in the root as buckets and
ignore all files in the root. You can use `CreateBucket` to create
folders under the root, and put a directory marker to create an empty
folder below them (see [Object names](#object-names)).

When using `PutObject` or `DeleteObject`, rclone will automatically
create or clean up empty folders. If you don't want to clean up empty
folders automatically, use `--directory-markers` (see [Object
names](#object-names)). The deprecated `--no-cleanup` does the same.

When using `ListObjects` with the delimiter `/`, rclone lists the
directory the prefix is in, showing its subdirectories as common
prefixes, including empty ones. Without a delimiter the listing is
recursive: rclone walks the directory tree below the prefix, reading
only as many directories as it needs to fill each page, and lists
empty directories as their directory markers (see below). Any other
delimiter is supported too, but needs the whole directory tree below
the prefix walking, unless the delimiter is in the directory names.

Versioning is not supported (see [Design goals](#design-goals)).

Conditional writes, `PutObject` and `CompleteMultipartUpload` with
`If-None-Match` or `If-Match`, are supported. The conditions are
checked before the object is written, and again as it is moved into
place when it is written to a temporary object first. This happens for
multipart uploads and, for `PutObject`, with remotes which can upload
partial files (such as local disk) or with `--vfs-cache-mode minimal`
or above. The second check is atomic against other writes through
`serve s3`, but neither is atomic against changes made to the remote
some other way. If the remote doesn't support the `--etag-hash`,
objects have no `ETag` so `If-Match` with an `ETag` always fails.

Metadata will only be saved in memory (see [Design
goals](#design-goals)) other than the rclone `mtime` metadata which
will be set as the modification time of the file. The
metadata of at most `--metadata-max-objects` objects (default `100000`,
`0` for no limit) of each user (each access key) is kept; after that
the metadata of the user's least recently used object is forgotten. The metadata of an object is
ignored once the object has been changed some other way, for example
by another `--auth-proxy` user or directly on the backend. Object tags
are kept with the metadata in the same way.

### Object names

`serve s3` stores objects as files in the backend, so object keys are
mapped to file paths rather than treated as the opaque strings AWS S3
allows. Keys must be in canonical path form: keys that contain `..` or
`.` path segments, repeated slashes (`//`), or a leading slash are
rejected with a `400 Bad Request` (`InvalidArgument`) instead of being
normalised, since normalising them could alias two distinct keys to
the same file or resolve a key outside its bucket. This matches the
behaviour of other S3 servers such as MinIO.

A key ending in `/`, such as `dir/`, is a directory marker, standing
for the directory `dir`. Putting an empty directory marker creates the
directory (one with data is rejected with `400 Bad Request`), and
deleting it removes the directory if it is empty. Directory markers
are found by `HeadObject`, `GetObject` and `CopyObject` for any
directory, but only the markers of empty directories, and of the
directories a marker was put for, are listed as objects, as other
directories may not have been made by putting a marker. The markers
put are remembered in memory with the metadata (see
[Limitations](#limitations)), so after a restart, or once forgotten,
the marker of a directory holding other keys is no longer listed.
While a marker is remembered its directory isn't removed when the
last key below it is deleted.

With `--directory-markers` every directory is listed as a directory
marker, so the markers are listed after a restart too, as needed by
clients which rely on them, such as rclone's s3 backend with
`--s3-directory-markers`. As every directory has a marker, a directory
isn't removed when the last key below it is deleted. Deleting the
marker of a directory which holds other keys stops it being listed,
and the directory is then removed with the last key below it, but this
is only remembered in memory, like the markers put without
`--directory-markers`.

As keys are file paths, a key can't be both an object and a directory
holding other objects, for example `a/b` and `a/b/c`. Writing an
object which would need this fails with `400 Bad Request`
(`InvalidRequest`).

### Compatibility

`serve s3` implements the parts of the S3 API that S3 clients commonly
use to store and fetch objects. Features it doesn't support are
refused with `501 NotImplemented`, or answered as AWS S3 answers for a
bucket without that feature configured, rather than being silently
ignored.

| Feature | Supported | Notes |
| ------- | --------- | ----- |
| `ListBuckets`, `CreateBucket`, `DeleteBucket`, `HeadBucket`, `GetBucketLocation` | Yes | Buckets are the directories in the root of the remote. |
| `ListObjects`, `ListObjectsV2` | Yes | Prefixes, delimiters, markers, `start-after`, continuation tokens, `fetch-owner` and `encoding-type=url` all work. Delimiters other than `/` need the whole directory tree walking. |
| `HeadObject`, `GetObject` | Yes | Including `Range`, `partNumber`, the `response-*` header overrides and the `If-Match`, `If-None-Match`, `If-Modified-Since` and `If-Unmodified-Since` conditions. |
| `PutObject` | Yes | Including `Content-MD5`, `aws-chunked` uploads and uploads with no `Content-Length`. |
| `CopyObject` | Yes | Including the metadata and tagging directives and the `x-amz-copy-source-if-*` conditions. |
| `DeleteObject`, `DeleteObjects` | Yes | |
| Multipart uploads | Yes | `CreateMultipartUpload`, `UploadPart`, `UploadPartCopy`, `CompleteMultipartUpload`, `AbortMultipartUpload`, `ListMultipartUploads` and `ListParts`. The `ETag` of the object is its hash, not the `-N` suffixed one AWS gives. The 5 MiB minimum part size isn't enforced. |
| Conditional writes | Partial | `If-Match` and `If-None-Match` on `PutObject` and `CompleteMultipartUpload` are checked, but not atomically against changes made to the remote some other way (see [Limitations](#limitations)). |
| Authentication | Partial | AWS Signature Version 4, in headers, presigned URLs and browser form (`POST`) uploads. Signature Version 2 isn't supported. |
| Anonymous access | Partial | All requests are allowed without `--auth-key` or `--auth-proxy`, and none are with them, as buckets and objects can't be made public. |
| Metadata | Partial | `x-amz-meta-*`, the storage class and the standard headers such as `Content-Type` are kept in memory only (see [Limitations](#limitations)), except the modification time. The storage class is only recorded, so doesn't change how the object is stored. |
| Directory markers | Partial | Keys ending in `/` are stored as directories, so can't hold data. A marker put for a directory holding other keys is only listed while it is remembered in memory, unless `--directory-markers` is set (see [Object names](#object-names)). |
| Checksums | Partial | The `x-amz-checksum-*` of a `PutObject` (CRC32, CRC32C, CRC64NVME, SHA1 or SHA256) is checked and returned with the metadata. The `Content-MD5` and `x-amz-checksum-*` of the bodies of other requests, such as `DeleteObjects`, are checked. The checksums of multipart uploads aren't supported. |
| `GetObjectAttributes` | Partial | Everything but the checksums of multipart uploads. |
| Object tagging | Partial | `GetObjectTagging`, `PutObjectTagging` and `DeleteObjectTagging` work, but tags are kept in memory with the metadata. |
| Bucket owner | No | `serve s3` has no AWS account IDs, so `x-amz-expected-bucket-owner` and `x-amz-source-expected-bucket-owner` are ignored. |
| ACLs | Partial | `GetBucketAcl` and `GetObjectAcl` give the owner full control. Only the `private` ACL can be set. |
| CORS | Partial | Preflight (`OPTIONS`) requests are answered, allowing any origin. CORS configuration (`PutBucketCors`) isn't supported. |
| Server side encryption | No | SSE-S3 (`AES256`) is accepted but the data isn't encrypted. SSE-KMS and SSE-C are refused. |
| Versioning | No | Buckets are reported as unversioned and `ListObjectVersions` lists each object as version `null`. Enabling versioning is refused. |
| Object lock, retention and legal hold | No | |
| Bucket configuration | No | Bucket policies, tagging, lifecycle, logging, encryption, website, replication, notifications and the like. Getting them fails as for a bucket without them configured. |
| `SelectObjectContent`, `RestoreObject`, torrents | No | |

The [ceph s3-tests](https://github.com/ceph/s3-tests) can be run
against `serve s3` to check its compatibility. See
[cmd/serve/s3/s3tests](https://github.com/rclone/rclone/tree/master/cmd/serve/s3/s3tests)
for how.
