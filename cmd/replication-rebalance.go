/*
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
	"errors"
	"fmt"
	"io"

	"github.com/obstor/obstor/cmd/logger"
	"github.com/obstor/obstor/pkg/placement"
	"github.com/obstor/obstor/pkg/sync/errgroup"
)

// rebalanceVersion moves a version to disks selected by bucket policy.
func (s *erasureSets) rebalanceVersion(ctx context.Context, bucket, object, versionID string) error {
	p := bucketReplicationPolicy(bucket)
	if !p.Enabled() {
		return nil // turning replication off keeps existing copies
	}
	set := s.getHashedSet(object)
	want := placement.Place(pathJoin(bucket, object), s.layouts[set.setIndex], p)

	lk := set.NewNSLock(bucket, object)
	ctx, err := lk.GetLock(ctx, globalOperationTimeout)
	if err != nil {
		return err
	}
	defer lk.Unlock()

	disks := set.getDisks()
	metas, errs := readAllFileInfo(ctx, disks, bucket, object, versionID, true)
	src, holders := latestCopies(metas, errs)
	if len(holders) == 0 || (!src.Deleted && src.Erasure.DataBlocks != 1) {
		return nil // missing or erasure-coded version
	}
	isHolder := make(map[int]bool, len(holders))
	for _, d := range holders {
		isHolder[d] = true
	}
	defer ObjectPathUpdated(pathJoin(bucket, object))

	dist := hashOrder(pathJoin(bucket, object), len(want))
	tmpID := mustGetUUID()
	g := errgroup.WithNErrs(len(want))
	for i := range want {
		i := i
		g.Go(func() error {
			d := want[i]
			if disks[d] == nil {
				return errDiskNotFound
			}
			if src.Deleted {
				// Move delete markers with data versions to keep version lists consistent.
				if isHolder[d] {
					return nil
				}
				return disks[d].DeleteVersion(ctx, bucket, object, src, true)
			}
			fi := src
			fi.Erasure.ParityBlocks = len(want) - 1
			fi.Erasure.Distribution = dist
			fi.Erasure.Index = dist[i]
			if isHolder[d] && metas[d].Erasure.Index == fi.Erasure.Index && src.Erasure.ParityBlocks == fi.Erasure.ParityBlocks {
				return nil
			}
			if isHolder[d] {
				return disks[d].WriteMetadata(ctx, bucket, object, fi)
			}
			if len(src.Data) == 0 && src.Size > 0 {
				if err := copyParts(ctx, disks, holders, disks[d], bucket, object, tmpID, src); err != nil {
					return err
				}
			}
			return disks[d].RenameData(ctx, obstorMetaTmpBucket, tmpID, fi, bucket, object)
		}, i)
	}
	if err := reduceWriteQuorumErrs(ctx, g.Wait(), objectOpIgnoredErrs, placement.WriteQuorum(len(want))); err != nil {
		return err
	}

	keep := make(map[int]bool, len(want))
	for _, d := range want {
		keep[d] = true
	}
	for d := range disks {
		if keep[d] || disks[d] == nil || errs[d] != nil {
			continue
		}
		err := disks[d].DeleteVersion(ctx, bucket, object, FileInfo{Name: object, VersionID: versionID}, false)
		if err != nil && !errors.Is(err, errFileNotFound) && !errors.Is(err, errFileVersionNotFound) {
			logger.LogIf(ctx, err)
		}
	}
	return nil
}

// copyParts streams raw part files to temporary storage on dst.
func copyParts(ctx context.Context, disks []StorageAPI, holders []int, dst StorageAPI, bucket, object, tmpID string, fi FileInfo) error {
	for _, part := range fi.Parts {
		algo := fi.Erasure.GetChecksumInfo(part.Number).Algorithm
		size := bitrotShardFileSize(part.Size, fi.Erasure.ShardSize(), algo)
		name := fmt.Sprintf("part.%d", part.Number)
		var err error = errDiskNotFound
		for _, h := range holders {
			if disks[h] == nil {
				continue
			}
			var rc io.ReadCloser
			if rc, err = disks[h].ReadFileStream(ctx, bucket, pathJoin(object, fi.DataDir, name), 0, size); err != nil {
				continue
			}
			err = dst.CreateFile(ctx, obstorMetaTmpBucket, pathJoin(tmpID, fi.DataDir, name), size, rc)
			rc.Close()
			if err == nil {
				break
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// rebalanceReplicas moves versions in bucket. An empty name covers all buckets.
func rebalanceReplicas(ctx context.Context, objAPI ObjectLayer, bucket string) error {
	z, ok := objAPI.(*erasureServerPools)
	if !ok {
		return NotImplemented{}
	}
	buckets := []string{bucket}
	if bucket == "" {
		infos, err := objAPI.ListBuckets(ctx)
		if err != nil {
			return err
		}
		buckets = buckets[:0]
		for _, b := range infos {
			buckets = append(buckets, b.Name)
		}
	}
	for _, b := range buckets {
		var moved, failed int
		marker, versionMarker := "", ""
		for {
			res, err := objAPI.ListObjectVersions(ctx, b, "", marker, versionMarker, "", 1000)
			if err != nil {
				return err
			}
			for _, oi := range res.Objects {
				versionID := oi.VersionID
				if versionID == nullVersionID {
					versionID = ""
				}
				for _, pool := range z.serverPools {
					if err := pool.rebalanceVersion(ctx, b, oi.Name, versionID); err != nil {
						failed++
						logger.LogIf(ctx, fmt.Errorf("rebalance %s/%s: %w", b, oi.Name, err))
					}
				}
				moved++
			}
			if !res.IsTruncated {
				break
			}
			marker, versionMarker = res.NextMarker, res.NextVersionIDMarker
		}
		logger.Info("replication rebalance of bucket %s done: %d versions checked, %d failed", b, moved, failed)
	}
	return nil
}
