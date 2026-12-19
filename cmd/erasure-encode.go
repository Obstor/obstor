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
	"context"
	"io"
	"sync"

	"github.com/obstor/obstor/cmd/logger"
	"github.com/obstor/obstor/pkg/bpool"
)

// Write erasure-coded data to multiple disks in parallel.
type parallelWriter struct {
	writers     []io.Writer
	writeQuorum int
	errs        []error
}

// Writes data to writers in parallel.
func (p *parallelWriter) Write(ctx context.Context, blocks [][]byte) error {
	var wg sync.WaitGroup

	for i := range p.writers {
		if p.writers[i] == nil {
			p.errs[i] = errDiskNotFound
			continue
		}
		if p.errs[i] != nil {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, p.errs[i] = p.writers[i].Write(blocks[i])
			if p.errs[i] != nil {
				if wc, ok := p.writers[i].(io.Closer); ok {
					_ = wc.Close()
				}
				p.writers[i] = nil
			}
		}(i)
	}
	wg.Wait()

	return reduceWriteQuorumErrs(ctx, p.errs, objectOpIgnoredErrs, p.writeQuorum)
}

// Encode reads block N+1 while writing block N when bp is non-nil, using a second buffer from bp.
func (e *Erasure) Encode(ctx context.Context, src io.Reader, writers []io.Writer, buf []byte, bp *bpool.BytePoolCap, quorum int) (total int64, err error) {
	writer := &parallelWriter{
		writers:     writers,
		writeQuorum: quorum,
		errs:        make([]error, len(writers)),
	}

	// bufs[cur] fills from src while bufs[cur^1] is written.
	bufs := [2][]byte{buf, nil}
	var spare []byte
	defer func() {
		if spare != nil {
			bp.Put(spare)
		}
	}()

	var (
		cur      int
		inflight bool
		pending  int64
		done     = make(chan error, 1)
	)
	// wait blocks on the in-flight write and counts its bytes on success.
	wait := func() error {
		if !inflight {
			return nil
		}
		inflight = false
		if werr := <-done; werr != nil {
			logger.LogIf(ctx, werr)
			return werr
		}
		total += pending
		return nil
	}

	for {
		if bufs[cur] == nil {
			spare = bp.Get()
			bufs[cur] = spare[:len(buf)]
		}
		n, rerr := io.ReadFull(src, bufs[cur])
		if n > 0 {
			blocks, eerr := e.EncodeData(ctx, bufs[cur][:n])
			if werr := wait(); werr != nil {
				return 0, werr
			}
			if eerr != nil {
				logger.LogIf(ctx, eerr)
				return 0, eerr
			}
			if bp == nil {
				if werr := writer.Write(ctx, blocks); werr != nil {
					logger.LogIf(ctx, werr)
					return 0, werr
				}
				total += int64(n)
			} else {
				inflight, pending = true, int64(n)
				go func() { done <- writer.Write(ctx, blocks) }()
				cur ^= 1
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			if werr := wait(); werr != nil {
				return 0, werr
			}
			logger.LogIf(ctx, rerr)
			return 0, rerr
		}
	}
	if werr := wait(); werr != nil {
		return 0, werr
	}
	return total, nil
}
