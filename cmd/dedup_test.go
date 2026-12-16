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
	"io"
	"math/rand"
	"net/http"
	"strconv"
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
		dec, done, err := newDecompressReader(compressionAlgorithmDedup, bucket, bytes.NewReader(manifest), skip)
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
