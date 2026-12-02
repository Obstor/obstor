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
	"sync/atomic"
	"time"

	"github.com/obstor/obstor/cmd/logger"
	"github.com/obstor/obstor/pkg/sync/errgroup"
)

// purgeStrays deletes reachable copies outside current placement.
func (s *erasureSets) purgeStrays(ctx context.Context, bucket, object, versionID string, set *erasureObjects) {
	if !set.replica || atomic.LoadUint32(&replicasInUse) == 0 {
		return
	}
	keep := make(map[int]bool, len(set.replicaDisks))
	for _, d := range set.replicaDisks {
		keep[d] = true
	}
	disks := s.getHashedSet(object).getDisks()
	g := errgroup.WithNErrs(len(disks))
	for i := range disks {
		i := i
		g.Go(func() error {
			if keep[i] || disks[i] == nil {
				return nil
			}
			return disks[i].DeleteVersion(ctx, bucket, object, FileInfo{Name: object, VersionID: versionID}, false)
		}, i)
	}
	g.Wait()
}

// purgeOverwritten removes null versions left outside current placement.
// Cleanup sends one RPC per reachable disk outside placement.
// TODO: Skip cleanup if RenameData can rule out a foreign version.
func (s *erasureSets) purgeOverwritten(bucket, object string, set *erasureObjects, opts ObjectOptions, err error) {
	if err == nil && set.replica && !opts.Versioned {
		go s.purgeStrays(GlobalContext, bucket, object, "", set)
	}
}

// anyOffline reports whether any disk is unavailable.
func anyOffline(disks []StorageAPI) bool {
	for _, d := range disks {
		if d == nil || !d.IsOnline() {
			return true
		}
	}
	return false
}

// tombstone writes a null delete marker when a replica is offline.
func (er erasureObjects) tombstone(ctx context.Context, bucket, object string, modTime time.Time) {
	if !er.replica || !anyOffline(er.getDisks()) {
		return
	}
	fi := FileInfo{Name: object, Deleted: true, ModTime: modTime}
	logger.LogIf(ctx, er.deleteObjectVersion(ctx, bucket, object, 1, fi, true))
}

// healDeleteMarker propagates markers and clears tombstones once all disks are online.
func (er erasureObjects) healDeleteMarker(ctx context.Context, bucket, object string, marker FileInfo, holders []int, disks []StorageAPI, dryRun bool) error {
	if dryRun {
		return nil
	}
	defer ObjectPathUpdated(pathJoin(bucket, object))

	// Null delete markers in unversioned buckets are tombstones.
	tombstone := marker.VersionID == "" && !globalBucketVersioningSys.Enabled(bucket) && !globalBucketVersioningSys.Suspended(bucket)
	if tombstone && !anyOffline(disks) {
		return er.deleteObjectVersion(ctx, bucket, object, 1, FileInfo{Name: object}, false)
	}

	has := make(map[int]bool, len(holders))
	for _, i := range holders {
		has[i] = true
	}
	marker.Name = object
	g := errgroup.WithNErrs(len(disks))
	for i := range disks {
		i := i
		g.Go(func() error {
			if has[i] || disks[i] == nil {
				return nil
			}
			return disks[i].DeleteVersion(ctx, bucket, object, marker, true)
		}, i)
	}
	return reduceWriteQuorumErrs(ctx, g.Wait(), objectOpIgnoredErrs, 1)
}
