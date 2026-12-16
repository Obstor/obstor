/*
 * PGG Obstor, (C) 2026 PGG, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/obstor/obstor/cmd/logger"
	"github.com/obstor/obstor/pkg/hash"
	"github.com/obstor/obstor/pkg/madmin"
	sha256 "github.com/obstor/sha256-simd"
)

// Dedup records store SHA-256 and a 4-byte big-endian length.
// Content-defined chunks can be reused across edits.
// Chunks share dedup/<bucket>/ in the metadata bucket.
// Each chunk starts with an encoding byte before its data.
// Multipart manifests concatenate on the compression path.
const (
	compressionAlgorithmDedup = "obstor/dedup/v1"
	bucketCompressionDedup    = "dedup"

	dedupPrefix     = "dedup/"
	dedupSweepStamp = "dedup-sweep.last"
	dedupRecordSize = sha256.Size + 4

	// Average 1.25 MiB to limit lost reuse at part boundaries.
	dedupMinChunk = 256 << 10
	dedupMaxChunk = 4 << 20
	dedupCutMask  = uint64(1<<20-1) << 44

	dedupSweepInterval = 24 * time.Hour

	dedupRaw    = 0
	dedupPacked = 1 // zstd
)

// dedupGrace sets when unreferenced chunks can be swept.
var dedupGrace = 72 * time.Hour

// dedupGear keeps chunk boundaries stable across uploads.
var dedupGear = func() (t [256]uint64) {
	for i := range t {
		sum := sha256.Sum256([]byte{'g', 'e', 'a', 'r', byte(i)})
		t[i] = binary.BigEndian.Uint64(sum[:])
	}
	return t
}()

var dedupBuffers = sync.Pool{New: func() interface{} {
	b := make([]byte, dedupMaxChunk)
	return &b
}}

var dedupZstd, _ = zstd.NewWriter(nil)

var dedupUnzstd, _ = zstd.NewReader(nil, zstd.WithDecoderMaxMemory(dedupMaxChunk))

// dedupCut returns the first content-defined chunk's length.
func dedupCut(data []byte) int {
	if len(data) <= dedupMinChunk {
		return len(data)
	}
	var h uint64
	// Prime the 64-byte rolling hash before the minimum cut point.
	for i := dedupMinChunk - 64; i < len(data); i++ {
		h = h<<1 + dedupGear[data[i]]
		if i >= dedupMinChunk && h&dedupCutMask == 0 {
			return i + 1
		}
	}
	return len(data)
}

func dedupChunkKey(bucket string, sum []byte) string {
	name := hex.EncodeToString(sum)
	return path.Join(dedupPrefix, bucket, name[:2], name)
}

// newDedupReader stores chunks in bucket and streams their manifest.
func newDedupReader(bucket string, r io.Reader, on int64) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		// Close the manifest pipe with any storage error.
		pw.CloseWithError(dedupStore(GlobalContext, bucket, r, on, pw))
	}()
	return pr
}

// dedupStore writes chunks and manifest records in order.
func dedupStore(ctx context.Context, bucket string, r io.Reader, on int64, manifest io.Writer) error {
	objAPI := newObjectLayerFn()
	if objAPI == nil {
		return errServerNotInitialized
	}
	bufp := dedupBuffers.Get().(*[]byte)
	defer dedupBuffers.Put(bufp)
	buf := *bufp

	var total int64
	for n, eof := 0, false; ; {
		for n < len(buf) && !eof {
			m, err := r.Read(buf[n:])
			n += m
			if err == io.EOF {
				eof = true
			} else if err != nil {
				return err
			}
		}
		if n == 0 {
			break
		}
		cut := dedupCut(buf[:n])
		var rec [dedupRecordSize]byte
		sum := sha256.Sum256(buf[:cut])
		copy(rec[:], sum[:])
		binary.BigEndian.PutUint32(rec[sha256.Size:], uint32(cut))
		if err := dedupPutChunk(ctx, objAPI, bucket, sum, buf[:cut]); err != nil {
			return err
		}
		if _, err := manifest.Write(rec[:]); err != nil {
			return err
		}
		total += int64(cut)
		n = copy(buf, buf[cut:n])
	}
	if on > 0 && on != total {
		// Client did not send all data.
		return IncompleteBody{}
	}
	return nil
}

// dedupPutChunk stores a chunk unless a current copy exists.
func dedupPutChunk(ctx context.Context, objAPI ObjectLayer, bucket string, sum [sha256.Size]byte, chunk []byte) error {
	key := dedupChunkKey(bucket, sum[:])
	// Rewrite missing or unreadable chunks.
	if oi, err := objAPI.GetObjectInfo(ctx, obstorMetaBucket, key, ObjectOptions{}); err == nil {
		if time.Since(oi.ModTime) < dedupGrace/2 || dedupTouch(ctx, objAPI, key) == nil {
			return nil
		}
	}
	stored := append(make([]byte, 0, len(chunk)+1), dedupRaw)
	if packed := dedupZstd.EncodeAll(chunk, []byte{dedupPacked}); len(packed) < len(chunk)/10*9 {
		stored = packed
	} else {
		stored = append(stored, chunk...)
	}
	if err := globalDedupPending.charge(ctx, bucket, sum, int64(len(stored))); err != nil {
		return err
	}
	return dedupPutStored(ctx, objAPI, key, stored)
}

// dedupPendingMax limits tracked chunks per bucket (about 100 bytes each).
const dedupPendingMax = 1 << 20

// dedupPending charges uncommitted chunks against bucket quota.
// Per-node charges expire at dedupGrace or restart.
type dedupPending struct {
	mu     sync.Mutex
	chunks map[string]map[[sha256.Size]byte]dedupPendingChunk
	bytes  map[string]int64
}

type dedupPendingChunk struct {
	size int64
	at   time.Time
}

var globalDedupPending = &dedupPending{
	chunks: map[string]map[[sha256.Size]byte]dedupPendingChunk{},
	bytes:  map[string]int64{},
}

// charge reserves quota for a chunk before storage.
func (d *dedupPending) charge(ctx context.Context, bucket string, sum [sha256.Size]byte, size int64) error {
	if globalBucketQuotaSys == nil {
		return nil
	}
	if q, err := globalBucketQuotaSys.Get(bucket); err != nil || q == nil || q.Type != madmin.HardQuota || q.Quota == 0 {
		return nil
	}
	if err := enforceBucketQuota(ctx, bucket, size); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.chunks[bucket] == nil {
		d.chunks[bucket] = map[[sha256.Size]byte]dedupPendingChunk{}
	}
	if old, ok := d.chunks[bucket][sum]; ok {
		d.bytes[bucket] -= old.size
	} else if len(d.chunks[bucket]) >= dedupPendingMax {
		return BucketQuotaExceeded{Bucket: bucket}
	}
	d.chunks[bucket][sum] = dedupPendingChunk{size: size, at: time.Now()}
	d.bytes[bucket] += size
	return nil
}

// pendingBytes returns usage from uncommitted chunks in bucket.
func (d *dedupPending) pendingBytes(bucket string) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.bytes[bucket]
}

func (d *dedupPending) any(bucket string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.chunks[bucket]) > 0
}

// settle clears pending charges for committed chunks.
func (d *dedupPending) settle(bucket string, refs map[[sha256.Size]byte]struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for sum := range refs {
		if c, ok := d.chunks[bucket][sum]; ok {
			d.bytes[bucket] -= c.size
			delete(d.chunks[bucket], sum)
		}
	}
}

// expire forgets chunks old enough for the sweep to remove.
func (d *dedupPending) expire(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for bucket, chunks := range d.chunks {
		for sum, c := range chunks {
			if now.Sub(c.at) > dedupGrace {
				d.bytes[bucket] -= c.size
				delete(chunks, sum)
			}
		}
		if len(chunks) == 0 {
			delete(d.chunks, bucket)
			delete(d.bytes, bucket)
		}
	}
}

func dedupPutStored(ctx context.Context, objAPI ObjectLayer, key string, stored []byte) error {
	hr, err := hash.NewReader(bytes.NewReader(stored), int64(len(stored)), "", "", int64(len(stored)))
	if err != nil {
		return err
	}
	_, err = objAPI.PutObject(ctx, obstorMetaBucket, key, NewPutObjReader(hr), ObjectOptions{})
	return err
}

// dedupTouch refreshes chunk modtime in erasure mode.
func dedupTouch(ctx context.Context, objAPI ObjectLayer, key string) error {
	if !globalIsErasure {
		return NotImplemented{}
	}
	_, err := objAPI.PutObjectMetadata(ctx, obstorMetaBucket, key, ObjectOptions{
		MTime:       UTCNow(),
		UserDefined: map[string]string{ReservedMetadataPrefix + "dedup-renewed": "1"},
	})
	return err
}

func dedupGetStored(ctx context.Context, objAPI ObjectLayer, key string) ([]byte, error) {
	gr, err := objAPI.GetObjectNInfo(ctx, obstorMetaBucket, key, nil, http.Header{}, readLock, ObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	return io.ReadAll(gr)
}

// dedupCommitted settles quota and renews chunks after slow uploads.
func dedupCommitted(ctx context.Context, objAPI ObjectLayer, oi ObjectInfo, started time.Time) error {
	if oi.UserDefined[ReservedMetadataPrefix+"compression"] != compressionAlgorithmDedup {
		return nil
	}
	slow := time.Since(started) >= dedupGrace/4
	if !slow && !globalDedupPending.any(oi.Bucket) {
		return nil
	}
	refs := make(map[[sha256.Size]byte]struct{})
	err := dedupRefs(ctx, objAPI, oi, refs)
	if err == nil {
		globalDedupPending.settle(oi.Bucket, refs)
	}
	if !slow {
		// Leave unreadable manifests for a later read or sweep.
		return nil
	}
	for sum := range refs {
		if err != nil {
			break
		}
		key := dedupChunkKey(oi.Bucket, sum[:])
		var chunk ObjectInfo
		if chunk, err = objAPI.GetObjectInfo(ctx, obstorMetaBucket, key, ObjectOptions{}); err != nil || time.Since(chunk.ModTime) < dedupGrace/2 {
			continue
		}
		if err = dedupTouch(ctx, objAPI, key); err != nil {
			var stored []byte
			if stored, err = dedupGetStored(ctx, objAPI, key); err == nil {
				err = dedupPutStored(ctx, objAPI, key, stored)
			}
		}
	}
	if err == nil {
		return nil
	}
	// Delete the object version if its chunks cannot be read.
	opts := ObjectOptions{VersionID: oi.VersionID, Versioned: oi.VersionID != ""}
	if _, derr := objAPI.DeleteObject(ctx, oi.Bucket, oi.Name, opts); derr != nil {
		logger.LogIf(ctx, derr)
	}
	return fmt.Errorf("dedup: upload of %s/%s outlived its chunks, retry it: %w", oi.Bucket, oi.Name, err)
}

// dedupReader streams object data from a manifest, starting at skip.
type dedupReader struct {
	bucket   string
	manifest io.Reader
	skip     int64
	chunk    []byte
}

func (d *dedupReader) Read(p []byte) (int, error) {
	for len(d.chunk) == 0 {
		var rec [dedupRecordSize]byte
		if _, err := io.ReadFull(d.manifest, rec[:]); err != nil {
			// io.EOF between records marks the end of the object.
			return 0, err
		}
		size := int64(binary.BigEndian.Uint32(rec[sha256.Size:]))
		if size > dedupMaxChunk {
			return 0, fmt.Errorf("dedup: bucket %s manifest names a %d byte chunk, over the %d byte limit", d.bucket, size, dedupMaxChunk)
		}
		if d.skip >= size {
			d.skip -= size
			continue
		}
		objAPI := newObjectLayerFn()
		if objAPI == nil {
			return 0, errServerNotInitialized
		}
		key := dedupChunkKey(d.bucket, rec[:sha256.Size])
		// Fetch whole chunks sequentially. Prefetch if large GETs become slow.
		plain, err := dedupGetStored(GlobalContext, objAPI, key)
		switch {
		case err != nil:
		case len(plain) == 0:
			err = io.ErrUnexpectedEOF
		case plain[0] == dedupPacked:
			plain, err = dedupUnzstd.DecodeAll(plain[1:], make([]byte, 0, size))
		default:
			plain = plain[1:]
		}
		if err == nil && int64(len(plain)) != size {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return 0, fmt.Errorf("dedup: bucket %s chunk %s: %w", d.bucket, path.Base(key), err)
		}
		d.chunk = plain[d.skip:]
		d.skip = 0
	}
	n := copy(p, d.chunk)
	d.chunk = d.chunk[n:]
	return n, nil
}

func (d *dedupReader) Close() { d.chunk = nil }

// initDedupSweep reclaims unreferenced chunks daily.
func initDedupSweep(ctx context.Context, objAPI ObjectLayer) {
	if globalIsBackend {
		return
	}
	go func() {
		for {
			// Stagger startup so other nodes usually see a fresh sweep stamp.
			timer := time.NewTimer(time.Hour + time.Duration(rand.Int63n(int64(time.Hour))))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			globalDedupPending.expire(time.Now())
			logger.LogIf(ctx, dedupSweep(ctx, objAPI))
		}
	}()
}

func dedupSweep(ctx context.Context, objAPI ObjectLayer) error {
	lk := objAPI.NewNSLock(obstorMetaBucket, "dedup-sweep.lock")
	ctx, err := lk.GetLock(ctx, globalOperationTimeout)
	if err != nil {
		return err
	}
	defer lk.Unlock()

	start := time.Now()
	if stamp, err := readConfig(ctx, objAPI, dedupSweepStamp); err == nil {
		last, _ := time.Parse(time.RFC3339, string(stamp))
		if start.Sub(last) < dedupSweepInterval {
			return nil
		}
	}
	skipped := false
	for marker := ""; ; {
		res, err := objAPI.ListObjects(ctx, obstorMetaBucket, dedupPrefix, marker, SlashSeparator, 1000)
		if err != nil {
			return err
		}
		for _, dir := range res.Prefixes {
			bucket := strings.Trim(strings.TrimPrefix(dir, dedupPrefix), SlashSeparator)
			removed, err := dedupSweepBucket(ctx, objAPI, bucket, start.Add(-dedupGrace))
			if err != nil {
				// Keep the sweep stamp so the next pass retries.
				skipped = true
				logger.LogIf(ctx, fmt.Errorf("dedup: sweep of bucket %s skipped: %w", bucket, err))
			} else if removed > 0 {
				logger.Info("dedup: removed %d unreferenced chunks of bucket %s", removed, bucket)
			}
		}
		if !res.IsTruncated {
			break
		}
		marker = res.NextMarker
	}
	if skipped {
		return nil
	}
	return saveConfig(ctx, objAPI, dedupSweepStamp, []byte(start.Format(time.RFC3339)))
}

// dedupSweepBucket deletes expired, unreferenced chunks.
func dedupSweepBucket(ctx context.Context, objAPI ObjectLayer, bucket string, cutoff time.Time) (removed int, err error) {
	// Keep one 32-byte hash per chunk in memory.
	refs := make(map[[sha256.Size]byte]struct{})
	if err = dedupHealthy(ctx, objAPI); err != nil {
		return 0, err
	}
	// A deleted bucket leaves only unreferenced chunks.
	if _, err = objAPI.GetBucketInfo(ctx, bucket); err == nil {
		err = dedupManifests(ctx, objAPI, bucket, func(oi ObjectInfo) error {
			return dedupRefs(ctx, objAPI, oi, refs)
		})
	} else if _, gone := err.(BucketNotFound); gone {
		err = nil
	}
	if err == nil {
		// Recheck drive health because missing drives can hide manifests.
		err = dedupHealthy(ctx, objAPI)
	}
	if err != nil {
		return 0, err
	}

	prefix := dedupPrefix + bucket + SlashSeparator
	for marker := ""; ; {
		res, err := objAPI.ListObjects(ctx, obstorMetaBucket, prefix, marker, "", 1000)
		if err != nil {
			return removed, err
		}
		for _, oi := range res.Objects {
			var sum [sha256.Size]byte
			if n, err := hex.Decode(sum[:], []byte(path.Base(oi.Name))); err != nil || n != len(sum) {
				continue
			}
			if _, live := refs[sum]; live || !oi.ModTime.Before(cutoff) {
				continue
			}
			// Recheck age under the chunk lock in case an upload renewed it.
			_, err := objAPI.DeleteObject(ctx, obstorMetaBucket, oi.Name, ObjectOptions{OlderThan: cutoff})
			if isErrPreconditionFailed(err) || isErrObjectNotFound(err) {
				continue
			}
			if err != nil {
				return removed, err
			}
			removed++
		}
		if !res.IsTruncated {
			return removed, nil
		}
		marker = res.NextMarker
	}
}

// dedupHealthy requires all drives to be online and healed.
func dedupHealthy(ctx context.Context, objAPI ObjectLayer) error {
	if !globalIsErasure {
		return nil
	}
	info, errs := objAPI.StorageInfo(ctx)
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	for _, disk := range info.Disks {
		if disk.State != madmin.DriveStateOk || disk.Healing {
			return fmt.Errorf("drive %s is %s (healing %v)", disk.Endpoint, disk.State, disk.Healing)
		}
	}
	return nil
}

// dedupManifests calls fn for each deduplicated version.
func dedupManifests(ctx context.Context, objAPI ObjectLayer, bucket string, fn func(ObjectInfo) error) error {
	visit := func(objects []ObjectInfo) error {
		for _, oi := range objects {
			// Fetch internal metadata directly from each object.
			oi, err := objAPI.GetObjectInfo(ctx, bucket, oi.Name, ObjectOptions{VersionID: oi.VersionID, Versioned: oi.VersionID != ""})
			if _, marker := err.(MethodNotAllowed); marker || isErrObjectNotFound(err) || isErrVersionNotFound(err) {
				// Skip delete markers and versions removed since listing.
				continue
			}
			if err != nil {
				return err
			}
			if oi.UserDefined[ReservedMetadataPrefix+"compression"] != compressionAlgorithmDedup {
				continue
			}
			if err = fn(oi); err != nil {
				return err
			}
		}
		return nil
	}
	if !globalIsErasure {
		// FS mode has no versions.
		for marker := ""; ; {
			res, err := objAPI.ListObjects(ctx, bucket, "", marker, "", 1000)
			if err == nil {
				err = visit(res.Objects)
			}
			if err != nil || !res.IsTruncated {
				return err
			}
			marker = res.NextMarker
		}
	}
	for marker, versionMarker := "", ""; ; {
		res, err := objAPI.ListObjectVersions(ctx, bucket, "", marker, versionMarker, "", 1000)
		if err == nil {
			err = visit(res.Objects)
		}
		if err != nil || !res.IsTruncated {
			return err
		}
		marker, versionMarker = res.NextMarker, res.NextVersionIDMarker
	}
}

// dedupRefs adds manifest chunk hashes to refs.
func dedupRefs(ctx context.Context, objAPI ObjectLayer, oi ObjectInfo, refs map[[sha256.Size]byte]struct{}) error {
	opts := ObjectOptions{VersionID: oi.VersionID, Versioned: oi.VersionID != "", RawManifest: true}
	gr, err := objAPI.GetObjectNInfo(ctx, oi.Bucket, oi.Name, nil, http.Header{}, readLock, opts)
	if isErrObjectNotFound(err) || isErrVersionNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = gr.Close() }()
	manifest, err := io.ReadAll(gr)
	if err != nil {
		return err
	}
	if len(manifest)%dedupRecordSize != 0 {
		return fmt.Errorf("manifest of %s/%s (version %q) is %d bytes, not a multiple of %d", oi.Bucket, oi.Name, oi.VersionID, len(manifest), dedupRecordSize)
	}
	for ; len(manifest) > 0; manifest = manifest[dedupRecordSize:] {
		var sum [sha256.Size]byte
		copy(sum[:], manifest)
		refs[sum] = struct{}{}
	}
	return nil
}
