/*
 * MinIO Cloud Storage, (C) 2016-2020 MinIO, Inc.
 * PGG Obstor, (C) 2021-2026 PGG, Inc.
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
	"crypto/rand"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	humanize "github.com/dustin/go-humanize"
	"github.com/obstor/obstor/pkg/bpool"
)

type badDisk struct{ StorageAPI }

func (a badDisk) String() string {
	return "bad-disk"
}

func (a badDisk) AppendFile(ctx context.Context, volume string, path string, buf []byte) error {
	return errFaultyDisk
}

func (a badDisk) ReadFileStream(ctx context.Context, volume, path string, offset, length int64) (io.ReadCloser, error) {
	return nil, errFaultyDisk
}

func (a badDisk) UpdateBloomFilter(ctx context.Context, oldest, current uint64) (*bloomFilterResponse, error) {
	return nil, errFaultyDisk
}

func (a badDisk) CreateFile(ctx context.Context, volume, path string, size int64, reader io.Reader) error {
	return errFaultyDisk
}

func (badDisk) Hostname() string {
	return ""
}

const oneMiByte = 1 * humanize.MiByte

var erasureEncodeTests = []struct {
	dataBlocks                   int
	onDisks, offDisks            int
	blocksize, data              int64
	offset                       int
	algorithm                    BitrotAlgorithm
	shouldFail, shouldFailQuorum bool
}{
	{dataBlocks: 2, onDisks: 4, offDisks: 0, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: BLAKE2b512, shouldFail: false, shouldFailQuorum: false},                             // 0
	{dataBlocks: 3, onDisks: 6, offDisks: 0, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 1, algorithm: SHA256, shouldFail: false, shouldFailQuorum: false},                                 // 1
	{dataBlocks: 4, onDisks: 8, offDisks: 2, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 2, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},                 // 2
	{dataBlocks: 5, onDisks: 10, offDisks: 3, blocksize: int64(blockSizeV2), data: oneMiByte, offset: oneMiByte, algorithm: BLAKE2b512, shouldFail: false, shouldFailQuorum: false},                    // 3
	{dataBlocks: 6, onDisks: 12, offDisks: 4, blocksize: int64(blockSizeV2), data: oneMiByte, offset: oneMiByte, algorithm: BLAKE2b512, shouldFail: false, shouldFailQuorum: false},                    // 4
	{dataBlocks: 7, onDisks: 14, offDisks: 5, blocksize: int64(blockSizeV2), data: 0, offset: 0, shouldFail: false, algorithm: SHA256, shouldFailQuorum: false},                                        // 5
	{dataBlocks: 8, onDisks: 16, offDisks: 7, blocksize: int64(blockSizeV2), data: 0, offset: 0, shouldFail: false, algorithm: DefaultBitrotAlgorithm, shouldFailQuorum: false},                        // 6
	{dataBlocks: 2, onDisks: 4, offDisks: 2, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: BLAKE2b512, shouldFail: false, shouldFailQuorum: true},                              // 7
	{dataBlocks: 4, onDisks: 8, offDisks: 4, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: SHA256, shouldFail: false, shouldFailQuorum: true},                                  // 8
	{dataBlocks: 7, onDisks: 14, offDisks: 7, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: true},                 // 9
	{dataBlocks: 8, onDisks: 16, offDisks: 8, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: true},                 // 10
	{dataBlocks: 5, onDisks: 10, offDisks: 3, blocksize: int64(oneMiByte), data: oneMiByte, offset: 0, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},                  // 11
	{dataBlocks: 3, onDisks: 6, offDisks: 1, blocksize: int64(blockSizeV2), data: oneMiByte, offset: oneMiByte / 2, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},     // 12
	{dataBlocks: 2, onDisks: 4, offDisks: 0, blocksize: int64(oneMiByte / 2), data: oneMiByte, offset: oneMiByte/2 + 1, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false}, // 13
	{dataBlocks: 4, onDisks: 8, offDisks: 0, blocksize: int64(oneMiByte - 1), data: oneMiByte, offset: oneMiByte - 1, algorithm: BLAKE2b512, shouldFail: false, shouldFailQuorum: false},               // 14
	{dataBlocks: 8, onDisks: 12, offDisks: 2, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 2, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},                // 15
	{dataBlocks: 8, onDisks: 10, offDisks: 1, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},                // 16
	{dataBlocks: 10, onDisks: 14, offDisks: 0, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 17, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},              // 17
	{dataBlocks: 2, onDisks: 6, offDisks: 2, blocksize: int64(oneMiByte), data: oneMiByte, offset: oneMiByte / 2, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: false},       // 18
	{dataBlocks: 10, onDisks: 16, offDisks: 8, blocksize: int64(blockSizeV2), data: oneMiByte, offset: 0, algorithm: DefaultBitrotAlgorithm, shouldFail: false, shouldFailQuorum: true},                // 19
}

func TestErasureEncode(t *testing.T) {
	for i, test := range erasureEncodeTests {
		setup, err := newErasureTestSetup(test.dataBlocks, test.onDisks-test.dataBlocks, test.blocksize)
		if err != nil {
			t.Fatalf("Test %d: failed to create test setup: %v", i, err)
		}
		disks := setup.disks
		erasure, err := NewErasure(context.Background(), test.dataBlocks, test.onDisks-test.dataBlocks, test.blocksize)
		if err != nil {
			setup.Remove()
			t.Fatalf("Test %d: failed to create ErasureStorage: %v", i, err)
		}
		bp := bpool.NewBytePoolCap(1, int(test.blocksize), 2*int(test.blocksize))
		buffer := bp.Get()

		data := make([]byte, test.data)
		if _, err = io.ReadFull(rand.Reader, data); err != nil {
			setup.Remove()
			t.Fatalf("Test %d: failed to generate random test data: %v", i, err)
		}
		writers := make([]io.Writer, len(disks))
		for i, disk := range disks {
			if disk == OfflineDisk {
				continue
			}
			writers[i] = newBitrotWriter(disk, "testbucket", "object", erasure.ShardFileSize(int64(len(data[test.offset:]))), test.algorithm, erasure.ShardSize(), false)
		}
		n, err := erasure.Encode(context.Background(), bytes.NewReader(data[test.offset:]), writers, buffer, bp, erasure.dataBlocks+1)
		closeBitrotWriters(writers)
		if err != nil && !test.shouldFail {
			t.Errorf("Test %d: should pass but failed with: %v", i, err)
		}
		if err == nil && test.shouldFail {
			t.Errorf("Test %d: should fail but it passed", i)
		}
		for i, w := range writers {
			if w == nil {
				disks[i] = OfflineDisk
			}
		}
		if err == nil {
			if length := int64(len(data[test.offset:])); n != length {
				t.Errorf("Test %d: invalid number of bytes written: got: #%d want #%d", i, n, length)
			}
			writers := make([]io.Writer, len(disks))
			for i, disk := range disks {
				if disk == nil {
					continue
				}
				writers[i] = newBitrotWriter(disk, "testbucket", "object2", erasure.ShardFileSize(int64(len(data[test.offset:]))), test.algorithm, erasure.ShardSize(), false)
			}
			for j := range disks[:test.offDisks] {
				switch w := writers[j].(type) {
				case *wholeBitrotWriter:
					w.disk = badDisk{nil}
				case *streamingBitrotWriter:
					w.closeWithErr(errFaultyDisk)
				}
			}
			if test.offDisks > 0 {
				writers[0] = nil
			}
			n, err = erasure.Encode(context.Background(), bytes.NewReader(data[test.offset:]), writers, buffer, bp, erasure.dataBlocks+1)
			closeBitrotWriters(writers)
			if err != nil && !test.shouldFailQuorum {
				t.Errorf("Test %d: should pass but failed with: %v", i, err)
			}
			if err == nil && test.shouldFailQuorum {
				t.Errorf("Test %d: should fail but it passed", i)
			}
			if err == nil {
				if length := int64(len(data[test.offset:])); n != length {
					t.Errorf("Test %d: invalid number of bytes written: got: #%d want #%d", i, n, length)
				}
			}
		}
		setup.Remove()
	}
}

// Benchmarks

func benchmarkErasureEncode(data, parity, dataDown, parityDown int, size int64, b *testing.B) {
	setup, err := newErasureTestSetup(data, parity, blockSizeV2)
	if err != nil {
		b.Fatalf("failed to create test setup: %v", err)
	}
	defer setup.Remove()
	erasure, err := NewErasure(context.Background(), data, parity, blockSizeV2)
	if err != nil {
		b.Fatalf("failed to create ErasureStorage: %v", err)
	}
	disks := setup.disks
	buffer := make([]byte, blockSizeV2, 2*blockSizeV2)
	content := make([]byte, size)

	for i := 0; i < dataDown; i++ {
		disks[i] = OfflineDisk
	}
	for i := data; i < data+parityDown; i++ {
		disks[i] = OfflineDisk
	}

	b.ResetTimer()
	b.SetBytes(size)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		writers := make([]io.Writer, len(disks))
		for i, disk := range disks {
			if disk == OfflineDisk {
				continue
			}
			disk.Delete(context.Background(), "testbucket", "object", false)
			writers[i] = newBitrotWriter(disk, "testbucket", "object",
				erasure.ShardFileSize(size), DefaultBitrotAlgorithm, erasure.ShardSize(), false)
		}
		_, err := erasure.Encode(context.Background(), bytes.NewReader(content), writers, buffer, nil, erasure.dataBlocks+1)
		closeBitrotWriters(writers)
		if err != nil {
			panic(err)
		}
	}
}

func BenchmarkErasureEncodeQuick(b *testing.B) {
	const size = 12 * 1024 * 1024
	b.Run(" 00|00 ", func(b *testing.B) { benchmarkErasureEncode(2, 2, 0, 0, size, b) })
	b.Run(" 00|X0 ", func(b *testing.B) { benchmarkErasureEncode(2, 2, 0, 1, size, b) })
	b.Run(" X0|00 ", func(b *testing.B) { benchmarkErasureEncode(2, 2, 1, 0, size, b) })
}

func BenchmarkErasureEncode_4_64KB(b *testing.B) {
	const size = 64 * 1024
	b.Run(" 00|00 ", func(b *testing.B) { benchmarkErasureEncode(2, 2, 0, 0, size, b) })
	b.Run(" 00|X0 ", func(b *testing.B) { benchmarkErasureEncode(2, 2, 0, 1, size, b) })
	b.Run(" X0|00 ", func(b *testing.B) { benchmarkErasureEncode(2, 2, 1, 0, size, b) })
}

func BenchmarkErasureEncode_8_20MB(b *testing.B) {
	const size = 20 * 1024 * 1024
	b.Run(" 0000|0000 ", func(b *testing.B) { benchmarkErasureEncode(4, 4, 0, 0, size, b) })
	b.Run(" 0000|X000 ", func(b *testing.B) { benchmarkErasureEncode(4, 4, 0, 1, size, b) })
	b.Run(" X000|0000 ", func(b *testing.B) { benchmarkErasureEncode(4, 4, 1, 0, size, b) })
	b.Run(" 0000|XXX0 ", func(b *testing.B) { benchmarkErasureEncode(4, 4, 0, 3, size, b) })
	b.Run(" XXX0|0000 ", func(b *testing.B) { benchmarkErasureEncode(4, 4, 3, 0, size, b) })
}

func BenchmarkErasureEncode_12_30MB(b *testing.B) {
	const size = 30 * 1024 * 1024
	b.Run(" 000000|000000 ", func(b *testing.B) { benchmarkErasureEncode(6, 6, 0, 0, size, b) })
	b.Run(" 000000|X00000 ", func(b *testing.B) { benchmarkErasureEncode(6, 6, 0, 1, size, b) })
	b.Run(" X00000|000000 ", func(b *testing.B) { benchmarkErasureEncode(6, 6, 1, 0, size, b) })
	b.Run(" 000000|XXXXX0 ", func(b *testing.B) { benchmarkErasureEncode(6, 6, 0, 5, size, b) })
	b.Run(" XXXXX0|000000 ", func(b *testing.B) { benchmarkErasureEncode(6, 6, 5, 0, size, b) })
}

func BenchmarkErasureEncode_16_40MB(b *testing.B) {
	const size = 40 * 1024 * 1024
	b.Run(" 00000000|00000000 ", func(b *testing.B) { benchmarkErasureEncode(8, 8, 0, 0, size, b) })
	b.Run(" 00000000|X0000000 ", func(b *testing.B) { benchmarkErasureEncode(8, 8, 0, 1, size, b) })
	b.Run(" X0000000|00000000 ", func(b *testing.B) { benchmarkErasureEncode(8, 8, 1, 0, size, b) })
	b.Run(" 00000000|XXXXXXX0 ", func(b *testing.B) { benchmarkErasureEncode(8, 8, 0, 7, size, b) })
	b.Run(" XXXXXXX0|00000000 ", func(b *testing.B) { benchmarkErasureEncode(8, 8, 7, 0, size, b) })
}

// delayedBlockReader returns at most one block per Read after a fixed delay.
type delayedBlockReader struct {
	data  []byte
	block int
	delay time.Duration
}

func (r *delayedBlockReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.delay)
	n := copy(p[:min(len(p), r.block)], r.data)
	r.data = r.data[n:]
	return n, nil
}

// delayedWriter delays each Write.
type delayedWriter struct{ delay time.Duration }

func (w delayedWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return len(p), nil
}

// BenchmarkErasureEncodeLatency models a large PUT with per-block client and drive latency.
func BenchmarkErasureEncodeLatency(b *testing.B) {
	const (
		size       = 32 * humanize.MiByte
		readDelay  = 2 * time.Millisecond
		writeDelay = 2 * time.Millisecond
	)
	erasure, err := NewErasure(context.Background(), 4, 4, blockSizeV2)
	if err != nil {
		b.Fatal(err)
	}
	content := make([]byte, size)
	bench := func(b *testing.B, bp *bpool.BytePoolCap) {
		buffer := make([]byte, blockSizeV2, 2*blockSizeV2)
		writers := make([]io.Writer, 8)
		b.SetBytes(size)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for j := range writers {
				writers[j] = delayedWriter{delay: writeDelay}
			}
			src := &delayedBlockReader{data: content, block: blockSizeV2, delay: readDelay}
			if _, err := erasure.Encode(context.Background(), src, writers, buffer, bp, erasure.dataBlocks+1); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("lockstep", func(b *testing.B) { bench(b, nil) })
	b.Run("overlap", func(b *testing.B) { bench(b, bpool.NewBytePoolCap(1, blockSizeV2, 2*blockSizeV2)) })
}

// recordingWriter keeps a copy of writes and can fail at a given one.
type recordingWriter struct {
	data   bytes.Buffer
	delay  time.Duration
	failAt int // first failing Write, -1 for never
	writes int
	active *atomic.Int32
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.active.Add(1)
	defer w.active.Add(-1)
	time.Sleep(w.delay)
	if w.writes == w.failAt {
		return 0, errFaultyDisk
	}
	w.writes++
	return w.data.Write(p)
}

// countingReader serves fixed chunks, counts bytes consumed, and returns err when data runs out.
type countingReader struct {
	data  []byte
	chunk int
	read  int
	err   error
}

func (r *countingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p[:min(len(p), r.chunk)], r.data)
	r.data = r.data[n:]
	r.read += n
	return n, nil
}

func TestErasureEncodeOverlap(t *testing.T) {
	const (
		dataBlocks, parityBlocks = 4, 2
		blockSize                = 64 * humanize.KiByte
	)
	ctx := context.Background()
	erasure, err := NewErasure(ctx, dataBlocks, parityBlocks, blockSize)
	if err != nil {
		t.Fatal(err)
	}
	newWriters := func(active *atomic.Int32, failing int, failAt int) ([]*recordingWriter, []io.Writer) {
		recs := make([]*recordingWriter, dataBlocks+parityBlocks)
		writers := make([]io.Writer, len(recs))
		for i := range recs {
			recs[i] = &recordingWriter{delay: time.Millisecond, failAt: -1, active: active}
			if i < failing {
				recs[i].failAt = failAt
			}
			writers[i] = recs[i]
		}
		return recs, writers
	}
	newBuffers := func() ([]byte, *bpool.BytePoolCap) {
		bp := bpool.NewBytePoolCap(1, blockSize, 2*blockSize)
		return bp.Get(), bp
	}

	t.Run("shards match per-block encoding", func(t *testing.T) {
		data := make([]byte, 5*blockSize+blockSize/2)
		if _, err := io.ReadFull(rand.Reader, data); err != nil {
			t.Fatal(err)
		}
		want := make([]bytes.Buffer, dataBlocks+parityBlocks)
		for off := 0; off < len(data); off += blockSize {
			block := append([]byte(nil), data[off:min(off+blockSize, len(data))]...)
			shards, err := erasure.EncodeData(ctx, block)
			if err != nil {
				t.Fatal(err)
			}
			for i := range shards {
				want[i].Write(shards[i])
			}
		}
		var active atomic.Int32
		recs, writers := newWriters(&active, 0, -1)
		buf, bp := newBuffers()
		src := &countingReader{data: data, chunk: 10000, err: io.EOF}
		n, err := erasure.Encode(ctx, src, writers, buf, bp, dataBlocks+1)
		if err != nil {
			t.Fatal(err)
		}
		if n != int64(len(data)) {
			t.Fatalf("wrote %d bytes, want %d", n, len(data))
		}
		for i := range recs {
			if !bytes.Equal(recs[i].data.Bytes(), want[i].Bytes()) {
				t.Fatalf("shard %d differs from per-block encoding", i)
			}
		}
	})

	t.Run("write quorum failure stops reading", func(t *testing.T) {
		data := make([]byte, 10*blockSize)
		var active atomic.Int32
		_, writers := newWriters(&active, parityBlocks, 2)
		buf, bp := newBuffers()
		src := &countingReader{data: data, chunk: blockSize, err: io.EOF}
		n, err := erasure.Encode(ctx, src, writers, buf, bp, dataBlocks+1)
		if !errors.Is(err, errErasureWriteQuorum) {
			t.Fatalf("got err %v, want %v", err, errErasureWriteQuorum)
		}
		if n != 0 {
			t.Fatalf("got %d bytes on error, want 0", n)
		}
		if active.Load() != 0 {
			t.Fatal("write still in flight after Encode returned")
		}
		// Block 2 fails; at most block 3 is read meanwhile.
		if src.read > 4*blockSize {
			t.Fatalf("read %d bytes after write quorum failure, want at most %d", src.read, 4*blockSize)
		}
	})

	t.Run("read error waits for in-flight write", func(t *testing.T) {
		data := make([]byte, 2*blockSize+blockSize/2)
		errClientGone := errors.New("client gone")
		var active atomic.Int32
		recs, writers := newWriters(&active, 0, -1)
		buf, bp := newBuffers()
		src := &countingReader{data: data, chunk: blockSize, err: errClientGone}
		n, err := erasure.Encode(ctx, src, writers, buf, bp, dataBlocks+1)
		if !errors.Is(err, errClientGone) {
			t.Fatalf("got err %v, want %v", err, errClientGone)
		}
		if n != 0 {
			t.Fatalf("got %d bytes on error, want 0", n)
		}
		if active.Load() != 0 {
			t.Fatal("write still in flight after Encode returned")
		}
		// Partial block read before the error is still written.
		for i := range recs {
			if recs[i].writes != 3 {
				t.Fatalf("writer %d got %d writes, want 3", i, recs[i].writes)
			}
		}
	})
}
