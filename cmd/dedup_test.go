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
	"errors"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/obstor/obstor/pkg/hash"
	sha256 "github.com/obstor/sha256-simd"
)

func dedupTestChunks(data []byte) (sums [][sha256.Size]byte) {
	for len(data) > 0 {
		cut := dedupCut(data[:min(len(data), dedupMaxChunk)])
		sums = append(sums, sha256.Sum256(data[:cut]))
		data = data[cut:]
	}
	return sums
}

// A single insertion changes only nearby chunks.
func TestDedupCut(t *testing.T) {
	data := make([]byte, 48<<20)
	rand.New(rand.NewSource(7)).Read(data)

	before := dedupTestChunks(data)
	if avg := len(data) / len(before); avg < 1<<19 || avg > 5<<19 {
		t.Fatalf("average chunk is %d bytes over %d chunks", avg, len(before))
	}
	for off := 0; off < len(data); {
		cut := dedupCut(data[off:min(len(data), off+dedupMaxChunk)])
		if off += cut; off < len(data) && (cut < dedupMinChunk || cut > dedupMaxChunk) {
			t.Fatalf("chunk of %d bytes is outside [%d, %d]", cut, dedupMinChunk, dedupMaxChunk)
		}
	}

	edited := append(append(append([]byte{}, data[:20<<20]...), 'x'), data[20<<20:]...)
	seen := make(map[[sha256.Size]byte]bool)
	for _, s := range before {
		seen[s] = true
	}
	after := dedupTestChunks(edited)
	fresh := 0
	for _, s := range after {
		if !seen[s] {
			fresh++
		}
	}
	if fresh == 0 || fresh > 3 {
		t.Fatalf("%d of %d chunks changed after a one byte insert, want 1 to 3", fresh, len(after))
	}
	if cut := dedupCut(make([]byte, dedupMaxChunk)); cut != dedupMaxChunk {
		t.Fatalf("constant data cut at %d, want the forced cut at %d", cut, dedupMaxChunk)
	}
}

func TestDedupObjects(t *testing.T) {
	ExecObjectLayerTest(t, testDedupObjects)
}

// Test round trips, ranges, chunk reuse, and sweeping.
func testDedupObjects(obj ObjectLayer, instanceType string, t TestErrHandler) {
	defer pinBucketGlobals(instanceType)()
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	ctx := context.Background()
	bucket := getRandomBucketName()
	if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatalf("%s: %v", instanceType, err)
	}

	put := func(name string, data []byte) {
		t.Helper()
		plain, err := hash.NewReader(bytes.NewReader(data), int64(len(data)), "", "", int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		manifest := newCompressReader(compressionAlgorithmDedup, bucket, plain, int64(len(data)))
		defer manifest.Close()
		hr, err := hash.NewReader(manifest, -1, "", "", int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		_, err = obj.PutObject(ctx, bucket, name, NewPutObjReader(hr).withPlain(plain), ObjectOptions{UserDefined: map[string]string{
			ReservedMetadataPrefix + "compression": compressionAlgorithmDedup,
			ReservedMetadataPrefix + "actual-size": strconv.Itoa(len(data)),
		}})
		if err != nil {
			t.Fatalf("%s: put %s: %v", instanceType, name, err)
		}
	}
	get := func(name string, rs *HTTPRangeSpec) ([]byte, ObjectInfo, error) {
		gr, err := obj.GetObjectNInfo(ctx, bucket, name, rs, http.Header{}, readLock, ObjectOptions{})
		if err != nil {
			return nil, ObjectInfo{}, err
		}
		defer gr.Close()
		b, err := io.ReadAll(gr)
		return b, gr.ObjInfo, err
	}
	chunks := func() (n int) {
		res, err := obj.ListObjects(ctx, obstorMetaBucket, dedupPrefix+bucket+SlashSeparator, "", "", 1000)
		if err != nil {
			t.Fatalf("%s: list chunks: %v", instanceType, err)
		}
		return len(res.Objects)
	}
	sweep := func() int {
		t.Helper()
		n, err := dedupSweepBucket(ctx, obj, bucket, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatalf("%s: sweep: %v", instanceType, err)
		}
		return n
	}

	monday := make([]byte, 20<<20)
	rand.New(rand.NewSource(3)).Read(monday)
	// Change one row near the start of Tuesday's backup.
	tuesday := append(append(append([]byte{}, monday[:1<<20]...), []byte("a new row")...), monday[1<<20:]...)

	put("monday", monday)
	first := chunks()
	if first != len(dedupTestChunks(monday)) {
		t.Fatalf("%s: %d chunks stored, want %d", instanceType, first, len(dedupTestChunks(monday)))
	}
	got, oi, err := get("monday", nil)
	if err != nil || !bytes.Equal(got, monday) {
		t.Fatalf("%s: read back %d bytes (%v), want %d", instanceType, len(got), err, len(monday))
	}
	if oi.ETag != getMD5Hash(monday) || oi.Size != int64(len(monday)) {
		t.Fatalf("%s: ETag %s size %d, want plain MD5 %s size %d", instanceType, oi.ETag, oi.Size, getMD5Hash(monday), len(monday))
	}
	for _, rs := range []*HTTPRangeSpec{{Start: 0, End: 0}, {Start: 5<<20 + 3, End: 9<<20 + 1}, {Start: -1000, IsSuffixLength: true}, {Start: 19 << 20, End: -1}} {
		off, length, err := rs.GetOffsetLength(int64(len(monday)))
		if err != nil {
			t.Fatal(err)
		}
		if got, _, err := get("monday", rs); err != nil || !bytes.Equal(got, monday[off:off+length]) {
			t.Fatalf("%s: range %+v returned %d bytes (%v), want %d", instanceType, rs, len(got), err, length)
		}
	}

	put("tuesday", tuesday)
	if added := chunks() - first; added < 1 || added > 2 {
		t.Fatalf("%s: second backup added %d chunks, want 1 or 2", instanceType, added)
	}
	if n := sweep(); n != 0 {
		t.Fatalf("%s: sweep removed %d referenced chunks", instanceType, n)
	}

	if _, err := obj.DeleteObject(ctx, bucket, "monday", ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := sweep(); n < 1 || n > 2 {
		t.Fatalf("%s: sweep removed %d chunks after deleting the first backup, want 1 or 2", instanceType, n)
	}
	if got, _, err := get("tuesday", nil); err != nil || !bytes.Equal(got, tuesday) {
		t.Fatalf("%s: surviving backup read %d bytes (%v), want %d", instanceType, len(got), err, len(tuesday))
	}

	// Keep young chunks through a sweep even when unreferenced.
	if _, err := obj.DeleteObject(ctx, bucket, "tuesday", ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if n, err := dedupSweepBucket(ctx, obj, bucket, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("%s: sweep inside the grace period removed %d (%v)", instanceType, n, err)
	}
	if n := sweep(); n != first || chunks() != 0 {
		t.Fatalf("%s: final sweep removed %d of %d, %d left", instanceType, n, first, chunks())
	}

	// Reject uploads shorter than their declared size.
	if _, err := io.ReadAll(newCompressReader(compressionAlgorithmDedup, bucket, bytes.NewReader(monday[:10]), 20)); err == nil {
		t.Fatalf("%s: short body accepted", instanceType)
	}
}

func TestDedupSweepVersions(t *testing.T) {
	ExecObjectLayerTest(t, testDedupSweepVersions)
}

// Keep chunks referenced by noncurrent versions.
func testDedupSweepVersions(obj ObjectLayer, instanceType string, t TestErrHandler) {
	if instanceType != ErasureTestStr {
		return
	}
	defer pinBucketGlobals(instanceType)()
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	ctx := context.Background()
	bucket := getRandomBucketName()
	if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{VersioningEnabled: true}); err != nil {
		t.Fatal(err)
	}
	put := func(data []byte) string {
		t.Helper()
		plain, _ := hash.NewReader(bytes.NewReader(data), int64(len(data)), "", "", int64(len(data)))
		manifest := newCompressReader(compressionAlgorithmDedup, bucket, plain, int64(len(data)))
		defer manifest.Close()
		hr, _ := hash.NewReader(manifest, -1, "", "", int64(len(data)))
		oi, err := obj.PutObject(ctx, bucket, "backup", NewPutObjReader(hr).withPlain(plain), ObjectOptions{Versioned: true, UserDefined: map[string]string{
			ReservedMetadataPrefix + "compression": compressionAlgorithmDedup,
			ReservedMetadataPrefix + "actual-size": strconv.Itoa(len(data)),
		}})
		if err != nil || oi.VersionID == "" {
			t.Fatalf("put = %v, version %q", err, oi.VersionID)
		}
		return oi.VersionID
	}
	sweep := func() int {
		t.Helper()
		n, err := dedupSweepBucket(ctx, obj, bucket, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	old, cur := make([]byte, 3<<20), make([]byte, 3<<20)
	rand.New(rand.NewSource(11)).Read(old)
	rand.New(rand.NewSource(12)).Read(cur)
	oldID := put(old)
	put(cur)
	if _, err := obj.DeleteObject(ctx, bucket, "backup", ObjectOptions{Versioned: true}); err != nil {
		t.Fatal(err)
	}
	if n := sweep(); n != 0 {
		t.Fatalf("sweep removed %d chunks that versions still use", n)
	}
	gr, err := obj.GetObjectNInfo(ctx, bucket, "backup", nil, http.Header{}, readLock, ObjectOptions{VersionID: oldID, Versioned: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(gr)
	gr.Close()
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("old version read %d bytes (%v)", len(got), err)
	}
	if _, err := obj.DeleteObject(ctx, bucket, "backup", ObjectOptions{VersionID: oldID, Versioned: true}); err != nil {
		t.Fatal(err)
	}
	if n := sweep(); n != len(dedupTestChunks(old)) {
		t.Fatalf("sweep removed %d chunks after deleting the old version, want %d", n, len(dedupTestChunks(old)))
	}
}

func TestDedupChunkStore(t *testing.T) {
	ExecObjectLayerTest(t, testDedupChunkStore)
}

// Verify chunk compression and renewal before sweeping.
func testDedupChunkStore(obj ObjectLayer, instanceType string, t TestErrHandler) {
	defer pinBucketGlobals(instanceType)()
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	defer func(d time.Duration) { dedupGrace = d }(dedupGrace)
	ctx := context.Background()
	bucket := getRandomBucketName()
	if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}
	text := bytes.Repeat([]byte("a very compressible backup row\n"), 100000)
	store := func() []byte {
		t.Helper()
		manifest, err := io.ReadAll(newCompressReader(compressionAlgorithmDedup, bucket, bytes.NewReader(text), int64(len(text))))
		if err != nil {
			t.Fatalf("%s: store: %v", instanceType, err)
		}
		return manifest
	}
	manifest := store()
	for _, skip := range []int64{0, 1, 300 << 10, int64(len(text)) - 1} {
		dec, done, err := newDecompressReader(compressionAlgorithmDedup, bucket, bytes.NewReader(manifest), skip, -1)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(dec)
		done()
		if err != nil || !bytes.Equal(got, text[skip:]) {
			t.Fatalf("%s: skip %d read %d bytes (%v), want %d", instanceType, skip, len(got), err, int64(len(text))-skip)
		}
	}
	key := dedupChunkKey(bucket, manifest[:sha256.Size])
	first, err := obj.GetObjectInfo(ctx, obstorMetaBucket, key, ObjectOptions{})
	if err != nil || first.Size >= int64(len(text))/2 {
		t.Fatalf("%s: chunk stored as %d bytes (%v), want it compressed", instanceType, first.Size, err)
	}

	// Reuse fresh chunks without updating their timestamps.
	store()
	if oi, _ := obj.GetObjectInfo(ctx, obstorMetaBucket, key, ObjectOptions{}); !oi.ModTime.Equal(first.ModTime) {
		t.Fatalf("%s: fresh chunk was rewritten", instanceType)
	}
	// Renew older chunks and verify a sweep honors the new timestamp.
	time.Sleep(1100 * time.Millisecond)
	dedupGrace = time.Second
	store()
	renewed, err := obj.GetObjectInfo(ctx, obstorMetaBucket, key, ObjectOptions{})
	if err != nil || !renewed.ModTime.After(first.ModTime) {
		t.Fatalf("%s: old chunk not renewed: %v then %v (%v)", instanceType, first.ModTime, renewed.ModTime, err)
	}
	if _, err = obj.DeleteObject(ctx, obstorMetaBucket, key, ObjectOptions{OlderThan: renewed.ModTime}); !isErrPreconditionFailed(err) {
		t.Fatalf("%s: delete of a renewed chunk = %v, want PreConditionFailed", instanceType, err)
	}
	if got, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest)}); err != nil || !bytes.Equal(got, text) {
		t.Fatalf("%s: read after renewal: %d bytes (%v)", instanceType, len(got), err)
	}

	// Fail reads when a chunk is missing or has the wrong size.
	short := append([]byte{}, manifest...)
	short[sha256.Size+3]++
	if _, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(short)}); err == nil {
		t.Fatalf("%s: chunk length mismatch went unnoticed", instanceType)
	}
	if _, err = obj.DeleteObject(ctx, obstorMetaBucket, key, ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest)}); err == nil {
		t.Fatalf("%s: missing chunk went unnoticed", instanceType)
	}
	// Reject commits with missing chunks.
	oi := ObjectInfo{Bucket: bucket, Name: "gone", UserDefined: map[string]string{ReservedMetadataPrefix + "compression": compressionAlgorithmDedup}}
	hr, _ := hash.NewReader(bytes.NewReader(manifest), int64(len(manifest)), "", "", int64(len(text)))
	if _, err = obj.PutObject(ctx, bucket, "gone", NewPutObjReader(hr), ObjectOptions{UserDefined: map[string]string{
		ReservedMetadataPrefix + "compression": compressionAlgorithmDedup,
		ReservedMetadataPrefix + "actual-size": strconv.Itoa(len(text)),
	}}); err != nil {
		t.Fatal(err)
	}
	if err = dedupCommitted(ctx, obj, oi, time.Time{}); err == nil {
		t.Fatalf("%s: commit with a missing chunk accepted", instanceType)
	}
	if _, err = obj.GetObjectInfo(ctx, bucket, "gone", ObjectOptions{}); !isErrObjectNotFound(err) {
		t.Fatalf("%s: broken object kept: %v", instanceType, err)
	}
}

func TestDedupPendingChargedToQuota(t *testing.T) {
	ExecObjectLayerTest(t, testDedupPendingChargedToQuota)
}

// Charge uncommitted chunks against the bucket's hard quota.
func testDedupPendingChargedToQuota(obj ObjectLayer, instanceType string, t TestErrHandler) {
	defer pinBucketGlobals(instanceType)()
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	prev := globalDedupPending
	defer func() { globalDedupPending = prev }()
	globalDedupPending = &dedupPending{chunks: map[string]map[[sha256.Size]byte]dedupPendingChunk{}, bytes: map[string]int64{}}

	ctx := context.Background()
	bucket := getRandomBucketName()
	if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}
	const quota = 8 << 20
	if err := globalBucketMetadataSys.Update(bucket, bucketQuotaConfigFile, []byte(`{"quota":8388608,"quotatype":"hard"}`)); err != nil {
		t.Fatal(err)
	}

	// Abandoned uploads leave chunks without a manifest.
	rng := rand.New(rand.NewSource(1))
	var err error
	for i := 0; i < 8 && err == nil; i++ {
		data := make([]byte, 4<<20)
		rng.Read(data)
		err = dedupStore(ctx, bucket, bytes.NewReader(data), int64(len(data)), io.Discard)
	}
	if _, ok := err.(BucketQuotaExceeded); !ok {
		t.Fatalf("%s: abandoned uploads stored %d bytes of chunks past an %d byte quota: %v", instanceType, globalDedupPending.pendingBytes(bucket), quota, err)
	}
	if got := globalDedupPending.pendingBytes(bucket); got == 0 || got > quota {
		t.Fatalf("%s: pending = %d, want within the quota", instanceType, got)
	}

	// Settle committed chunks and expire old pending charges.
	var sums map[[sha256.Size]byte]struct{}
	globalDedupPending.mu.Lock()
	sums = make(map[[sha256.Size]byte]struct{})
	for sum := range globalDedupPending.chunks[bucket] {
		sums[sum] = struct{}{}
		break
	}
	globalDedupPending.mu.Unlock()
	before := globalDedupPending.pendingBytes(bucket)
	globalDedupPending.settle(bucket, sums)
	if after := globalDedupPending.pendingBytes(bucket); after >= before {
		t.Fatalf("%s: commit did not release pending bytes (%d -> %d)", instanceType, before, after)
	}
	globalDedupPending.expire(time.Now().Add(dedupGrace + time.Hour))
	if globalDedupPending.any(bucket) {
		t.Fatalf("%s: expired chunks still charged", instanceType)
	}
}

var errDedupTestCommit = errors.New("injected chunk commit failure")

// dedupTestLayer delays and counts chunk writes and reads.
type dedupTestLayer struct {
	ObjectLayer
	putDelay, getDelay         time.Duration
	failPut                    int32 // 1-based chunk write to fail, none when 0
	puts, putsActive, putsPeak atomic.Int32
	gets, getsActive, getsPeak atomic.Int32
}

func dedupTestPeak(peak *atomic.Int32, n int32) {
	for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
	}
}

func (l *dedupTestLayer) PutObject(ctx context.Context, bucket, object string, data *PutObjReader, opts ObjectOptions) (ObjectInfo, error) {
	if bucket != obstorMetaBucket || !strings.HasPrefix(object, dedupPrefix) {
		return l.ObjectLayer.PutObject(ctx, bucket, object, data, opts)
	}
	n := l.puts.Add(1)
	dedupTestPeak(&l.putsPeak, l.putsActive.Add(1))
	defer l.putsActive.Add(-1)
	if n == l.failPut {
		return ObjectInfo{}, errDedupTestCommit
	}
	time.Sleep(l.putDelay)
	return l.ObjectLayer.PutObject(ctx, bucket, object, data, opts)
}

func (l *dedupTestLayer) GetObjectNInfo(ctx context.Context, bucket, object string, rs *HTTPRangeSpec, h http.Header, lockType LockType, opts ObjectOptions) (*GetObjectReader, error) {
	if bucket != obstorMetaBucket || !strings.HasPrefix(object, dedupPrefix) {
		return l.ObjectLayer.GetObjectNInfo(ctx, bucket, object, rs, h, lockType, opts)
	}
	l.gets.Add(1)
	dedupTestPeak(&l.getsPeak, l.getsActive.Add(1))
	select {
	case <-time.After(l.getDelay):
	case <-ctx.Done():
		l.getsActive.Add(-1)
		return nil, ctx.Err()
	}
	gr, err := l.ObjectLayer.GetObjectNInfo(ctx, bucket, object, rs, h, lockType, opts)
	if err != nil {
		l.getsActive.Add(-1)
		return nil, err
	}
	return NewGetObjectReaderFromReader(gr, gr.ObjInfo, opts, func() {
		gr.Close()
		l.getsActive.Add(-1)
	})
}

// dedupTestManifest returns the expected manifest and chunk sizes.
func dedupTestManifest(data []byte) (manifest []byte, sizes []int) {
	for len(data) > 0 {
		cut := dedupCut(data[:min(len(data), dedupMaxChunk)])
		sum := sha256.Sum256(data[:cut])
		manifest = binary.BigEndian.AppendUint32(append(manifest, sum[:]...), uint32(cut))
		sizes = append(sizes, cut)
		data = data[cut:]
	}
	return manifest, sizes
}

func TestDedupPipeline(t *testing.T) {
	ExecObjectLayerTest(t, testDedupPipeline)
}

// Commit chunks concurrently and read them ahead without changing results.
func testDedupPipeline(obj ObjectLayer, instanceType string, t TestErrHandler) {
	defer pinBucketGlobals(instanceType)()
	defer setObjectLayer(obj)
	prev := globalDedupPending
	defer func() { globalDedupPending = prev }()
	globalDedupPending = &dedupPending{chunks: map[string]map[[sha256.Size]byte]dedupPendingChunk{}, bytes: map[string]int64{}}
	ctx := context.Background()
	bucket := getRandomBucketName()
	if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}
	// A hard quota makes every commit charge pending bytes.
	if err := globalBucketMetadataSys.Update(bucket, bucketQuotaConfigFile, []byte(`{"quota":1073741824,"quotatype":"hard"}`)); err != nil {
		t.Fatal(err)
	}
	store := func(l *dedupTestLayer, data []byte) ([]byte, error) {
		setObjectLayer(l)
		var manifest bytes.Buffer
		err := dedupStore(ctx, bucket, bytes.NewReader(data), int64(len(data)), &manifest)
		if n := l.putsActive.Load(); n != 0 {
			t.Fatalf("%s: %d chunk commits still running after dedupStore returned", instanceType, n)
		}
		return manifest.Bytes(), err
	}
	stored := func(manifest []byte) []byte {
		t.Helper()
		b, err := dedupGetStored(ctx, obj, dedupChunkKey(bucket, manifest[:sha256.Size]), nil)
		if err != nil {
			t.Fatalf("%s: read stored chunk: %v", instanceType, err)
		}
		return b
	}

	// Concurrent commits keep manifest order and charge each chunk once.
	data := make([]byte, 16<<20)
	rand.New(rand.NewSource(21)).Read(data)
	want, sizes := dedupTestManifest(data)
	layer := &dedupTestLayer{ObjectLayer: obj, putDelay: 10 * time.Millisecond}
	manifest, err := store(layer, data)
	if err != nil || !bytes.Equal(manifest, want) {
		t.Fatalf("%s: manifest of %d bytes (%v), want %d bytes in cut order", instanceType, len(manifest), err, len(want))
	}
	if peak := layer.putsPeak.Load(); peak < 2 || peak > dedupCommitWorkers {
		t.Fatalf("%s: %d concurrent chunk commits, want 2 to %d", instanceType, peak, dedupCommitWorkers)
	}
	var charged int64
	for _, size := range sizes {
		charged += int64(size) + 1
	}
	if got := globalDedupPending.pendingBytes(bucket); got != charged {
		t.Fatalf("%s: pending %d bytes, want %d for %d raw chunks", instanceType, got, charged, len(sizes))
	}
	// Random data skips zstd and is stored raw.
	if b := stored(manifest); b[0] != dedupRaw || len(b) != sizes[0]+1 {
		t.Fatalf("%s: random chunk stored as %d bytes with encoding %d, want %d raw", instanceType, len(b), b[0], sizes[0]+1)
	}
	if got, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest)}); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("%s: read back %d bytes (%v), want %d", instanceType, len(got), err, len(data))
	}

	// Repeated chunks in one upload are written and charged once.
	zeros := make([]byte, 4*dedupMaxChunk)
	before := globalDedupPending.pendingBytes(bucket)
	layer = &dedupTestLayer{ObjectLayer: obj, putDelay: 10 * time.Millisecond}
	zmanifest, err := store(layer, zeros)
	if want, _ := dedupTestManifest(zeros); err != nil || !bytes.Equal(zmanifest, want) {
		t.Fatalf("%s: zero manifest of %d bytes (%v), want %d", instanceType, len(zmanifest), err, len(want))
	}
	if n := layer.puts.Load(); n != 1 {
		t.Fatalf("%s: repeated chunk written %d times, want once", instanceType, n)
	}
	zstored := stored(zmanifest)
	if zstored[0] != dedupPacked || len(zstored) >= dedupMaxChunk/10 {
		t.Fatalf("%s: zero chunk stored as %d bytes with encoding %d, want packed", instanceType, len(zstored), zstored[0])
	}
	if got := globalDedupPending.pendingBytes(bucket) - before; got != int64(len(zstored)) {
		t.Fatalf("%s: repeated chunk charged %d bytes, want %d", instanceType, got, len(zstored))
	}
	var zsum [sha256.Size]byte
	copy(zsum[:], zmanifest)
	if err = globalDedupPending.charge(bucket, zsum, 100); err != nil {
		t.Fatal(err)
	}
	if got := globalDedupPending.pendingBytes(bucket) - before; got != 100 {
		t.Fatalf("%s: recharged chunk counts %d bytes, want its latest 100", instanceType, got)
	}
	if got, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(zmanifest)}); err != nil || !bytes.Equal(got, zeros) {
		t.Fatalf("%s: zero read back %d bytes (%v)", instanceType, len(got), err)
	}

	// Ranges fetch only overlapping chunks, ahead of the reader.
	for _, rg := range []struct{ skip, limit int64 }{{0, 0}, {0, 1}, {1, 1}, {5<<20 + 3, 4 << 20}, {int64(len(data)) - 1, 0}, {int64(sizes[0]), int64(sizes[1])}} {
		end := int64(len(data))
		if rg.limit > 0 {
			end = rg.skip + rg.limit
		}
		var overlap int32
		var off int64
		for _, size := range sizes {
			if off < end && off+int64(size) > rg.skip {
				overlap++
			}
			off += int64(size)
		}
		layer = &dedupTestLayer{ObjectLayer: obj, getDelay: 5 * time.Millisecond}
		setObjectLayer(layer)
		got, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest), skip: rg.skip, limit: rg.limit})
		if err != nil || !bytes.Equal(got, data[rg.skip:end]) {
			t.Fatalf("%s: skip %d limit %d read %d bytes (%v), want %d", instanceType, rg.skip, rg.limit, len(got), err, end-rg.skip)
		}
		if n := layer.gets.Load(); n != overlap {
			t.Fatalf("%s: skip %d limit %d fetched %d chunks, want %d", instanceType, rg.skip, rg.limit, n, overlap)
		}
		if n := layer.getsActive.Load(); n != 0 {
			t.Fatalf("%s: %d chunk reads still open after EOF", instanceType, n)
		}
		if peak := layer.getsPeak.Load(); peak > dedupReadAhead+1 || (overlap > dedupReadAhead && peak < 2) {
			t.Fatalf("%s: %d concurrent chunk reads for %d chunks, want 2 to %d", instanceType, peak, overlap, dedupReadAhead+1)
		}
	}

	// Close mid-stream cancels and waits for read-ahead.
	layer = &dedupTestLayer{ObjectLayer: obj, getDelay: 50 * time.Millisecond}
	setObjectLayer(layer)
	r := &dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest)}
	if _, err = io.ReadFull(r, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if n := layer.getsActive.Load(); n != 0 {
		t.Fatalf("%s: %d chunk reads still open after Close", instanceType, n)
	}
	if n := layer.gets.Load(); n != dedupReadAhead+1 {
		t.Fatalf("%s: %d chunk reads started before Close, want %d", instanceType, n, dedupReadAhead+1)
	}
	if n, err := r.Read(make([]byte, 10)); n != 0 || err == nil {
		t.Fatalf("%s: read after Close = %d, %v", instanceType, n, err)
	}

	// A failed commit fails the upload and stops new commits.
	rand.New(rand.NewSource(22)).Read(data)
	_, sizes = dedupTestManifest(data)
	layer = &dedupTestLayer{ObjectLayer: obj, putDelay: 10 * time.Millisecond, failPut: 2}
	if _, err = store(layer, data); !errors.Is(err, errDedupTestCommit) {
		t.Fatalf("%s: upload with a failed commit = %v", instanceType, err)
	}
	if n := layer.puts.Load(); n > 2*dedupCommitWorkers || int(n) >= len(sizes) {
		t.Fatalf("%s: %d of %d chunk commits started after a failure", instanceType, n, len(sizes))
	}
	layer = &dedupTestLayer{ObjectLayer: obj, failPut: 1}
	setObjectLayer(layer)
	if _, err = io.ReadAll(newDedupReader(bucket, bytes.NewReader(data), int64(len(data)))); !errors.Is(err, errDedupTestCommit) {
		t.Fatalf("%s: manifest stream after a failed commit = %v", instanceType, err)
	}

	// Every path returns its server tokens.
	pool := dedupTokenPool()
	if n := len(pool); n != 0 {
		t.Fatalf("%s: %d dedup tokens still held", instanceType, n)
	}
	// Without tokens, uploads and reads handle one chunk at a time.
	dedupTokens = make(chan struct{})
	defer func() { dedupTokens = pool }()
	rand.New(rand.NewSource(23)).Read(data)
	want, sizes = dedupTestManifest(data)
	layer = &dedupTestLayer{ObjectLayer: obj, putDelay: time.Millisecond, getDelay: time.Millisecond}
	if manifest, err = store(layer, data); err != nil || !bytes.Equal(manifest, want) {
		t.Fatalf("%s: serial manifest of %d bytes (%v), want %d", instanceType, len(manifest), err, len(want))
	}
	skip := int64(sizes[0]) + 7
	if got, err := io.ReadAll(&dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest), skip: skip}); err != nil || !bytes.Equal(got, data[skip:]) {
		t.Fatalf("%s: serial read %d bytes (%v), want %d", instanceType, len(got), err, int64(len(data))-skip)
	}
	if puts, gets := layer.putsPeak.Load(), layer.getsPeak.Load(); puts != 1 || gets != 1 {
		t.Fatalf("%s: %d concurrent commits and %d concurrent reads without tokens, want 1 each", instanceType, puts, gets)
	}
}

// Report dedup PUT throughput with and without commit latency.
func BenchmarkDedupStore(b *testing.B) {
	ExecObjectLayerTest(b, func(obj ObjectLayer, instanceType string, _ TestErrHandler) {
		if instanceType != ErasureTestStr {
			return
		}
		defer pinBucketGlobals(instanceType)()
		defer setObjectLayer(obj)
		ctx := context.Background()
		bucket := getRandomBucketName()
		if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
			b.Fatal(err)
		}
		data := make([]byte, 64<<20)
		var seed int64
		for _, delay := range []time.Duration{0, 20 * time.Millisecond} {
			b.Run("commit-latency="+delay.String(), func(b *testing.B) {
				setObjectLayer(&dedupTestLayer{ObjectLayer: obj, putDelay: delay})
				b.SetBytes(int64(len(data)))
				for range b.N {
					b.StopTimer()
					seed++
					rand.New(rand.NewSource(seed)).Read(data)
					b.StartTimer()
					if err := dedupStore(ctx, bucket, bytes.NewReader(data), int64(len(data)), io.Discard); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	})
}

// Report dedup GET throughput with and without fetch latency.
func BenchmarkDedupRead(b *testing.B) {
	ExecObjectLayerTest(b, func(obj ObjectLayer, instanceType string, _ TestErrHandler) {
		if instanceType != ErasureTestStr {
			return
		}
		defer pinBucketGlobals(instanceType)()
		defer setObjectLayer(obj)
		ctx := context.Background()
		bucket := getRandomBucketName()
		if err := obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
			b.Fatal(err)
		}
		data := make([]byte, 64<<20)
		rand.New(rand.NewSource(1)).Read(data)
		var manifest bytes.Buffer
		if err := dedupStore(ctx, bucket, bytes.NewReader(data), int64(len(data)), &manifest); err != nil {
			b.Fatal(err)
		}
		for _, delay := range []time.Duration{0, 5 * time.Millisecond} {
			b.Run("fetch-latency="+delay.String(), func(b *testing.B) {
				setObjectLayer(&dedupTestLayer{ObjectLayer: obj, getDelay: delay})
				b.SetBytes(int64(len(data)))
				for range b.N {
					r := &dedupReader{bucket: bucket, manifest: bytes.NewReader(manifest.Bytes())}
					if _, err := io.Copy(io.Discard, r); err != nil {
						b.Fatal(err)
					}
					r.Close()
				}
			})
		}
	})
}
