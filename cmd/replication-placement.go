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
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/obstor/obstor/cmd/logger"
	"github.com/obstor/obstor/pkg/placement"
)

// Replicated objects use one data shard on disks chosen by placement.Place.

const (
	replicasInUseFile  = "config/replication/in-use"
	replicaDefaultFile = "config/replication/default" // last applied cluster default
)

// replicasInUse flags current or past replication for scans and lookups.
var replicasInUse uint32

func markReplicasInUse() {
	if atomic.CompareAndSwapUint32(&replicasInUse, 0, 1) {
		if objAPI := newObjectLayerFn(); objAPI != nil {
			logger.LogIf(GlobalContext, saveConfig(GlobalContext, objAPI, replicasInUseFile, []byte("1")))
		}
	}
}

// initReplicasInUse restores replication state and rebalances on default changes.
func initReplicasInUse(ctx context.Context, objAPI ObjectLayer) {
	if _, err := readConfig(ctx, objAPI, replicasInUseFile); err == nil {
		atomic.StoreUint32(&replicasInUse, 1)
	}
	if globalReplicationPolicy.Enabled() {
		markReplicasInUse()
	}

	// Run rebalance on one node after a cluster default change.
	current := globalReplicationPolicy.String()
	last, err := readConfig(ctx, objAPI, replicaDefaultFile)
	if (err != nil && !globalReplicationPolicy.Enabled()) || string(last) == current {
		return
	}
	if _, ok := objAPI.(*erasureServerPools); !ok || (globalIsDistErasure && !globalEndpoints.FirstLocal()) {
		return
	}
	go func() {
		if err := rebalanceReplicas(GlobalContext, objAPI, ""); err != nil {
			logger.LogIf(GlobalContext, err)
			return
		}
		logger.LogIf(GlobalContext, saveConfig(GlobalContext, objAPI, replicaDefaultFile, []byte(current)))
	}()
}

// bucketReplicationPolicy resolves the effective policy for a bucket.
func bucketReplicationPolicy(bucket string) placement.Policy {
	if isObstorMetaBucketName(bucket) {
		return placement.Policy{}
	}
	if globalBucketMetadataSys != nil {
		if p, ok := globalBucketMetadataSys.replicaPolicy(bucket); ok {
			return p
		}
	}
	return globalReplicationPolicy
}

// setLayouts maps disks in each set to regions and nodes.
func setLayouts(endpoints Endpoints, setCount, setDriveCount int) ([][]placement.Disk, error) {
	layouts := make([][]placement.Disk, setCount)
	for i := range layouts {
		layouts[i] = make([]placement.Disk, setDriveCount)
		for j := range layouts[i] {
			ep := endpoints[i*setDriveCount+j]
			region, ok := globalReplicationTopology.RegionOf(ep.Host, ep.Hostname())
			if !ok && len(globalReplicationTopology) > 0 && ep.Host != "" {
				return nil, fmt.Errorf("%s does not map node %s to a region", placement.EnvRegions, ep.Host)
			}
			layouts[i][j] = placement.Disk{Region: region, Node: ep.Host}
		}
		if p := globalReplicationPolicy; p.Regions > placement.Regions(layouts[i]) {
			logger.Info("[warn] %s=%s wants %d regions, erasure set %d spans %d; copies fall back to extra nodes",
				placement.EnvReplication, p, p.Regions, i, placement.Regions(layouts[i]))
		}
	}
	return layouts, nil
}

// view selects disks by index, using negative indexes for missing copies.
func (er *erasureObjects) view(idx []int) *erasureObjects {
	pick := func(i int, all []StorageAPI) StorageAPI {
		if idx[i] < 0 {
			return nil
		}
		return all[idx[i]]
	}
	v := *er
	v.replica = true
	v.replicaDisks = idx
	v.setDriveCount = len(idx)
	v.defaultParityCount = len(idx) - 1
	v.getDisks = func() []StorageAPI {
		all := er.getDisks()
		disks := make([]StorageAPI, len(idx))
		for i := range idx {
			disks[i] = pick(i, all)
		}
		return disks
	}
	v.getEndpoints = func() []string {
		all := er.getEndpoints()
		eps := make([]string, len(idx))
		for i, d := range idx {
			if d >= 0 {
				eps[i] = all[d]
			}
		}
		return eps
	}
	return &v
}

// setFor returns the object set for writes and initial lookups.
func (s *erasureSets) setFor(bucket, object string) *erasureObjects {
	set := s.getHashedSet(object)
	p := bucketReplicationPolicy(bucket)
	if !p.Enabled() {
		return set
	}
	return set.view(placement.Place(pathJoin(bucket, object), s.layouts[set.setIndex], p))
}

// holderSet finds an alternate set holding an existing object version.
func (s *erasureSets) holderSet(ctx context.Context, bucket, object, versionID string, tried *erasureObjects) *erasureObjects {
	if atomic.LoadUint32(&replicasInUse) == 0 || isObstorMetaBucketName(bucket) {
		return nil
	}
	set := s.getHashedSet(object)
	metas, errs := readAllFileInfo(ctx, set.getDisks(), bucket, object, versionID, false)
	latest, holders := latestCopies(metas, errs)
	if len(holders) == 0 {
		return nil
	}
	if latest.Erasure.DataBlocks != 1 {
		if tried == set {
			return nil
		}
		return set
	}
	idx := make([]int, 1+latest.Erasure.ParityBlocks)
	for i := range idx {
		idx[i] = -1
	}
	for _, d := range holders {
		// Match each disk's shard index to its position in the distribution.
		for pos, shard := range latest.Erasure.Distribution {
			if shard == metas[d].Erasure.Index {
				idx[pos] = d
			}
		}
	}
	if slices.Equal(idx, tried.replicaDisks) {
		return nil
	}
	return set.view(idx)
}

// latestCopies returns the newest valid metadata and matching disk indexes.
func latestCopies(metas []FileInfo, errs []error) (latest FileInfo, holders []int) {
	for i := range metas {
		if errs[i] == nil && metas[i].IsValid() && (latest.ModTime.IsZero() || metas[i].ModTime.After(latest.ModTime)) {
			latest = metas[i]
		}
	}
	if latest.ModTime.IsZero() {
		return latest, nil
	}
	for i := range metas {
		if errs[i] == nil && metas[i].IsValid() && metas[i].ModTime.Equal(latest.ModTime) && metas[i].DataDir == latest.DataDir &&
			metas[i].Erasure.DataBlocks == latest.Erasure.DataBlocks && metas[i].Erasure.ParityBlocks == latest.Erasure.ParityBlocks {
			holders = append(holders, i)
		}
	}
	return latest, holders
}

// located retries fn on known holders after a not-found error.
func located[T any](ctx context.Context, s *erasureSets, bucket, object, versionID string, fn func(*erasureObjects) (T, error)) (T, error) {
	set := s.setFor(bucket, object)
	auditObjectErasureSet(ctx, object, set)
	v, err := fn(set)
	if isErrObjectNotFound(err) || isErrVersionNotFound(err) {
		if holder := s.holderSet(ctx, bucket, object, versionID, set); holder != nil {
			return fn(holder)
		}
	}
	return v, err
}

// foreignGeometry reports whether fi expects a different disk count.
func foreignGeometry(fi FileInfo, n int) bool {
	total := fi.Erasure.DataBlocks + fi.Erasure.ParityBlocks
	return !fi.Deleted && total > 0 && total != n
}
