// Copyright (c) 2026 PGG, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

// Conditional creation checks all pools.
func TestNoOverwriteAcrossPools(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dirs, err := getRandomDisks(8)
	if err != nil {
		t.Fatal(err)
	}
	defer removeRoots(dirs)
	pools := append(mustGetPoolEndpoints(dirs[:4]...), mustGetPoolEndpoints(dirs[4:]...)...)
	obj, _, err := initObjectLayer(ctx, pools)
	if err != nil {
		t.Fatal(err)
	}
	z := obj.(*erasureServerPools)
	const bucket = "bucket"
	if err := z.MakeBucketWithLocation(ctx, bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}
	body := []byte("body")
	reader := func() *PutObjReader {
		return mustGetPutObjReader(t, bytes.NewReader(body), int64(len(body)), "", "")
	}

	// Block multipart completion when another pool already holds the key.
	res, err := z.serverPools[0].NewMultipartUpload(ctx, bucket, "mp", ObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pi, err := z.serverPools[0].PutObjectPart(ctx, bucket, "mp", res, 1, reader(), ObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := z.serverPools[1].PutObject(ctx, bucket, "mp", reader(), ObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = z.CompleteMultipartUpload(ctx, bucket, "mp", res, []CompletePart{{PartNumber: 1, ETag: pi.ETag}}, ObjectOptions{NoOverwrite: true})
	if !isErrPreconditionFailed(err) {
		t.Fatalf("complete over an object in another pool = %v, want PreConditionFailed", err)
	}

	// Exactly one concurrent creator succeeds.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := z.PutObject(ctx, bucket, "race", reader(), ObjectOptions{NoOverwrite: true})
			if err == nil {
				wins.Add(1)
			} else if !isErrPreconditionFailed(err) {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d conditional creates succeeded, want 1", wins.Load())
	}
}
