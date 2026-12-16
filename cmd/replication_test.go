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
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	humanize "github.com/dustin/go-humanize"
	"github.com/obstor/obstor/pkg/madmin"
	"github.com/obstor/obstor/pkg/placement"
)

// holders returns roots of disks storing xl.meta for bucket/object.
func holders(disks []string, bucket, object string) (roots []string) {
	for _, d := range disks {
		if _, err := os.Stat(filepath.Join(d, bucket, object, xlStorageFormatFile)); err == nil {
			roots = append(roots, d)
		}
	}
	return roots
}

func TestReplicaPlacement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	globalReplicationPolicy = placement.Policy{Regions: 1, Nodes: 3}
	defer func() {
		globalReplicationPolicy = placement.Policy{}
		atomic.StoreUint32(&replicasInUse, 0)
	}()
	atomic.StoreUint32(&replicasInUse, 1)

	obj, disks, err := prepareErasure16(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.Shutdown(context.Background())
	defer removeRoots(disks)
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)

	const bucket = "bucket1"
	if err = obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}

	get := func(name string) []byte {
		t.Helper()
		r, err := obj.GetObjectNInfo(ctx, bucket, name, nil, nil, readLock, ObjectOptions{})
		if err != nil {
			t.Fatalf("get %s: %v", name, err)
		}
		defer r.Close()
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return data
	}

	small := []byte("hello replicas")
	big := bytes.Repeat([]byte("b"), 3*humanize.MiByte)
	for name, data := range map[string][]byte{"small": small, "dir/big": big} {
		if _, err = obj.PutObject(ctx, bucket, name, mustGetPutObjReader(t, bytes.NewReader(data), int64(len(data)), "", ""), ObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if n := len(holders(disks, bucket, name)); n != 3 {
			t.Fatalf("%s on %d disks, want 3", name, n)
		}
		if !bytes.Equal(get(name), data) {
			t.Fatalf("%s read back differs", name)
		}
	}

	// Multipart uploads use the same replica count.
	part := bytes.Repeat([]byte("p"), 5*humanize.MiByte)
	uploadID, err := obj.NewMultipartUpload(ctx, bucket, "mp", ObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pi, err := obj.PutObjectPart(ctx, bucket, "mp", uploadID, 1, mustGetPutObjReader(t, bytes.NewReader(part), int64(len(part)), "", ""), ObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = obj.CompleteMultipartUpload(ctx, bucket, "mp", uploadID, []CompletePart{{PartNumber: 1, ETag: pi.ETag}}, ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(holders(disks, bucket, "mp")); n != 3 || !bytes.Equal(get("mp"), part) {
		t.Fatalf("multipart on %d disks or content differs", n)
	}

	// List objects stored on only 3 of 16 disks.
	res, err := obj.ListObjects(ctx, bucket, "", "", "", 100)
	if err != nil || len(res.Objects) != 3 {
		t.Fatalf("list: %v, %d objects, want 3", err, len(res.Objects))
	}

	// Read from one surviving copy and heal missing replicas.
	h := holders(disks, bucket, "dir/big")
	for _, d := range h[:2] {
		os.RemoveAll(filepath.Join(d, bucket, "dir/big"))
	}
	if !bytes.Equal(get("dir/big"), big) {
		t.Fatal("read with one copy left differs")
	}
	if _, err = obj.HealObject(ctx, bucket, "dir/big", "", madmin.HealOpts{ScanMode: madmin.HealNormalScan}); err != nil {
		t.Fatal(err)
	}
	if n := len(holders(disks, bucket, "dir/big")); n != 3 {
		t.Fatalf("after heal on %d disks, want 3", n)
	}

	// Read after a policy change, then rebalance to the new placement.
	globalReplicationPolicy = placement.Policy{Regions: 1, Nodes: 5}
	if !bytes.Equal(get("small"), small) || !bytes.Equal(get("dir/big"), big) {
		t.Fatal("read after policy change differs")
	}
	if err = rebalanceReplicas(ctx, obj, bucket); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"small": small, "dir/big": big, "mp": part} {
		if n := len(holders(disks, bucket, name)); n != 5 {
			t.Fatalf("%s on %d disks after rebalance, want 5", name, n)
		}
		if !bytes.Equal(get(name), data) {
			t.Fatalf("%s differs after rebalance", name)
		}
	}
	globalReplicationPolicy = placement.Policy{Regions: 1, Nodes: 2}
	if err = rebalanceReplicas(ctx, obj, bucket); err != nil {
		t.Fatal(err)
	}
	if n := len(holders(disks, bucket, "dir/big")); n != 2 || !bytes.Equal(get("dir/big"), big) {
		t.Fatalf("shrink left %d copies or content differs", n)
	}

	// Rebalance data versions and delete markers together.
	versioned := ObjectOptions{Versioned: true}
	for v := 0; v < 3; v++ {
		if _, err = obj.PutObject(ctx, bucket, "ver", mustGetPutObjReader(t, bytes.NewReader(small), int64(len(small)), "", ""), versioned); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = obj.DeleteObject(ctx, bucket, "ver", versioned); err != nil {
		t.Fatal(err)
	}
	for _, p := range []placement.Policy{{Regions: 1, Nodes: 1}, {Regions: 1, Nodes: 3}, {Regions: 1, Nodes: 2}} {
		globalReplicationPolicy = p
		if err = rebalanceReplicas(ctx, obj, bucket); err != nil {
			t.Fatal(err)
		}
		vers, err := obj.ListObjectVersions(ctx, bucket, "ver", "", "", "", 100)
		if err != nil || len(vers.Objects) != 4 {
			t.Fatalf("%s: %d versions of ver (%v), want 4", p, len(vers.Objects), err)
		}
		if n := len(holders(disks, bucket, "ver")); n != p.Copies() {
			t.Fatalf("%s: ver on %d disks", p, n)
		}
		for _, oi := range vers.Objects {
			if oi.DeleteMarker {
				continue
			}
			r, err := obj.GetObjectNInfo(ctx, bucket, "ver", nil, nil, readLock, ObjectOptions{Versioned: true, VersionID: oi.VersionID})
			if err != nil {
				t.Fatalf("%s: get version %s: %v", p, oi.VersionID, err)
			}
			r.Close()
		}
	}

	// Verify healing preserves deletes made while a replica was offline.
	if _, err = obj.PutObject(ctx, bucket, "gone", mustGetPutObjReader(t, bytes.NewReader(big), int64(len(big)), "", ""), ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	sets := obj.(*erasureServerPools).serverPools[0]
	down := sets.setFor(bucket, "gone").replicaDisks[0]
	sets.erasureDisksMu.Lock()
	offline := sets.erasureDisks[0][down]
	sets.erasureDisks[0][down] = nil
	sets.erasureDisksMu.Unlock()
	if _, err = obj.DeleteObject(ctx, bucket, "gone", ObjectOptions{}); err != nil {
		t.Fatalf("delete with a copy offline: %v", err)
	}
	sets.erasureDisksMu.Lock()
	sets.erasureDisks[0][down] = offline
	sets.erasureDisksMu.Unlock()
	if _, err = obj.GetObjectInfo(ctx, bucket, "gone", ObjectOptions{}); !isErrObjectNotFound(err) {
		t.Fatalf("stat after delete with a stale copy: %v, want not found", err)
	}
	if _, err = obj.HealObject(ctx, bucket, "gone", "", madmin.HealOpts{}); err != nil && !isErrObjectNotFound(err) {
		t.Fatalf("heal of deleted object: %v", err)
	}
	if n := len(holders(disks, bucket, "gone")); n != 0 {
		t.Fatalf("deleted object still on %d disks after heal", n)
	}

	// Erasure-coded objects stay readable and deletable after a policy change.
	globalReplicationPolicy = placement.Policy{}
	if _, err = obj.PutObject(ctx, bucket, "stock", mustGetPutObjReader(t, bytes.NewReader(big), int64(len(big)), "", ""), ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	globalReplicationPolicy = placement.Policy{Regions: 1, Nodes: 2}
	if !bytes.Equal(get("stock"), big) {
		t.Fatal("stock object unreadable under a policy")
	}

	// Overwrite inline and on-disk erasure-coded objects under replication.
	globalReplicationPolicy = placement.Policy{}
	tiny := []byte("tiny inline object")
	if _, err = obj.PutObject(ctx, bucket, "stock-inline", mustGetPutObjReader(t, bytes.NewReader(tiny), int64(len(tiny)), "", ""), ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	globalReplicationPolicy = placement.Policy{Regions: 1, Nodes: 2}
	mid := bytes.Repeat([]byte("m"), 150000)
	for _, name := range []string{"stock", "stock-inline"} {
		if _, err = obj.PutObject(ctx, bucket, name, mustGetPutObjReader(t, bytes.NewReader(mid), int64(len(mid)), "", ""), ObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(get(name), mid) {
			t.Fatalf("%s: overwrite of a stock object reads back wrong", name)
		}
		for i := 0; len(holders(disks, bucket, name)) != 2; i++ {
			if i == 100 {
				t.Fatalf("%s on %d disks after overwrite, want 2", name, len(holders(disks, bucket, name)))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	for _, name := range []string{"small", "dir/big", "mp", "stock", "stock-inline"} {
		if _, err = obj.DeleteObject(ctx, bucket, name, ObjectOptions{}); err != nil {
			t.Fatalf("delete %s: %v", name, err)
		}
		if n := len(holders(disks, bucket, name)); n != 0 {
			t.Fatalf("%s still on %d disks after delete", name, n)
		}
	}
}

// Keep spare replicas until all target copies pass verification.
func TestRebalanceKeepsSourcesUntilVerified(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	globalReplicationPolicy = placement.Policy{Regions: 1, Nodes: 3}
	defer func() {
		globalReplicationPolicy = placement.Policy{}
		atomic.StoreUint32(&replicasInUse, 0)
	}()
	atomic.StoreUint32(&replicasInUse, 1)

	obj, disks, err := prepareErasure16(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.Shutdown(context.Background())
	defer removeRoots(disks)
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	pool := obj.(*erasureServerPools).serverPools[0]

	const bucket = "bucket1"
	if err = obj.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("b"), 3*humanize.MiByte)
	stray := ""
	// setup stores an object and moves one copy outside its placement.
	setup := func(name string) (target string) {
		t.Helper()
		if _, err := obj.PutObject(ctx, bucket, name, mustGetPutObjReader(t, bytes.NewReader(big), int64(len(big)), "", ""), ObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		h := holders(disks, bucket, name)
		held := map[string]bool{}
		for _, d := range h {
			held[d] = true
		}
		for _, d := range disks {
			if !held[d] {
				stray = d
				break
			}
		}
		if err := os.Rename(filepath.Join(h[0], bucket, name), filepath.Join(stray, bucket, name)); err != nil {
			t.Fatal(err)
		}
		return h[0]
	}
	has := func(root, name string) bool {
		_, err := os.Stat(filepath.Join(root, bucket, name, xlStorageFormatFile))
		return err == nil
	}

	// Keep spare copies when quorum succeeds with a target offline.
	target := setup("offline")
	set := pool.getHashedSet("offline")
	realDisks := set.getDisks
	set.getDisks = func() []StorageAPI {
		ds := append([]StorageAPI(nil), realDisks()...)
		for i, d := range ds {
			if d != nil && d.Endpoint().Path == target {
				ds[i] = nil
			}
		}
		return ds
	}
	if err := pool.rebalanceVersion(ctx, bucket, "offline", ""); err == nil {
		t.Fatal("rebalance with a target offline reported success")
	}
	set.getDisks = realDisks
	if !has(stray, "offline") {
		t.Fatal("copy outside the placement was deleted before its replacement was written")
	}
	if err := pool.rebalanceVersion(ctx, bucket, "offline", ""); err != nil {
		t.Fatal(err)
	}
	if has(stray, "offline") || !has(target, "offline") {
		t.Fatal("rebalance with all disks online did not finish the move")
	}

	// Keep spare copies when all sources fail bitrot checks.
	target = setup("corrupt")
	for _, d := range holders(disks, bucket, "corrupt") {
		parts, _ := filepath.Glob(filepath.Join(d, bucket, "corrupt", "*", "part.1"))
		for _, p := range parts {
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.WriteAt([]byte("garbage!"), 4096)
			f.Close()
		}
	}
	if err := pool.rebalanceVersion(ctx, bucket, "corrupt", ""); err == nil {
		t.Fatal("rebalance from corrupt sources reported success")
	}
	if has(target, "corrupt") || !has(stray, "corrupt") {
		t.Fatal("a corrupt copy was put in place or the stray copy was deleted")
	}
}
