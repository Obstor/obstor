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
	"encoding/gob"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/obstor/obstor/pkg/bucket/lifecycle"
	"github.com/obstor/obstor/pkg/bucket/policy"
	"github.com/obstor/obstor/pkg/event"
	iampolicy "github.com/obstor/obstor/pkg/iam/policy"
	"github.com/obstor/obstor/pkg/s3select/sql"
	"github.com/tinylib/msgp/msgp"
)

// Fuzz parsers that handle untrusted requests.

func FuzzSignV4Header(f *testing.F) {
	f.Add("AWS4-HMAC-SHA256 Credential=AKIA/20260101/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=abcd")
	f.Fuzz(func(t *testing.T, auth string) {
		_, _ = parseSignV4(auth, "us-east-1", serviceS3)
	})
}

func FuzzPreSignV4Query(f *testing.F) {
	f.Add("X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIA%2F20260101%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20260101T000000Z&X-Amz-Expires=60&X-Amz-SignedHeaders=host&X-Amz-Signature=ab")
	f.Fuzz(func(t *testing.T, raw string) {
		q, err := url.ParseQuery(raw)
		if err != nil {
			return
		}
		_, _ = parsePreSignV4(q, "us-east-1", serviceS3)
	})
}

func FuzzPostPolicyForm(f *testing.F) {
	f.Add([]byte(`{"expiration":"2030-01-01T00:00:00.000Z","conditions":[["eq","$bucket","b"],["starts-with","$key","u/"],["content-length-range",1,10]]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = parsePostPolicyForm(bytes.NewReader(data))
	})
}

func FuzzRangeSpec(f *testing.F) {
	f.Add("bytes=0-10")
	f.Add("bytes=-5")
	f.Fuzz(func(t *testing.T, s string) {
		if r, err := parseRequestRangeSpec(s); err == nil && r != nil {
			_, _, _ = r.GetOffsetLength(1 << 20)
		}
		_, _ = parseCopyPartRangeSpec(s)
	})
}

func FuzzXLMeta(f *testing.F) {
	f.Add([]byte("XL2 \x01\x00\x01\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = getFileInfoVersions(data, "bucket", "object")
		_, _ = getFileInfo(data, "bucket", "object", "", true)
	})
}

func FuzzDeleteObjectsXML(f *testing.F) {
	f.Add([]byte(`<Delete><Object><Key>a</Key><VersionId>null</VersionId></Object><Quiet>true</Quiet></Delete>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = xmlDecoder(bytes.NewReader(data), &DeleteObjectsRequest{}, int64(len(data)))
		_ = xmlDecoder(bytes.NewReader(data), &CompleteMultipartUpload{}, int64(len(data)))
	})
}

func FuzzPolicyDocuments(f *testing.F) {
	f.Add([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["*"]},"Action":["s3:GetObject"],"Resource":["arn:aws:s3:::b/*"],"Condition":{"IpAddress":{"aws:SourceIp":"10.0.0.0/8"}}}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if p, err := iampolicy.ParseConfig(bytes.NewReader(data)); err == nil {
			_ = p.IsAllowed(iampolicy.Args{AccountName: "u", Action: iampolicy.GetObjectAction, BucketName: "b", ObjectName: "o"})
		}
		if p, err := policy.ParseConfig(bytes.NewReader(data), "b"); err == nil {
			_ = p.IsAllowed(policy.Args{AccountName: "u", Action: policy.GetObjectAction, BucketName: "b", ObjectName: "o"})
		}
	})
}

func FuzzLifecycleXML(f *testing.F) {
	f.Add([]byte(`<LifecycleConfiguration><Rule><ID>r</ID><Status>Enabled</Status><Filter><Prefix>a</Prefix></Filter><Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if lc, err := lifecycle.ParseLifecycleConfig(bytes.NewReader(data)); err == nil {
			_ = lc.Validate()
		}
	})
}

func FuzzSelectSQL(f *testing.F) {
	f.Add("select s.a, count(*) from S3Object s where s.b > 1 and s.c like 'x%' limit 5")
	f.Fuzz(func(t *testing.T, q string) {
		if len(q) > 4096 || strings.Count(q, "(") > 64 {
			return
		}
		_, _ = sql.ParseSelectStatement(q)
	})
}

// Reject corrupt manifests and enforce declared lengths.
func FuzzDedupManifest(f *testing.F) {
	obj, dir, err := prepareFS()
	if err != nil {
		f.Fatal(err)
	}
	defer removeRoots([]string{dir})
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	ctx := context.Background()
	newAllSubsystems()
	if err = newTestConfig(globalObstorDefaultRegion, obj); err != nil {
		f.Fatal(err)
	}
	initAllSubsystems(ctx, obj)
	if err = obj.MakeBucketWithLocation(ctx, "fuzzdedup", BucketOptions{}); err != nil {
		f.Fatal(err)
	}
	var good bytes.Buffer
	if err = dedupStore(ctx, "fuzzdedup", strings.NewReader(strings.Repeat("obstor dedup fuzz seed ", 4096)), 0, &good); err != nil {
		f.Fatal(err)
	}
	f.Add(good.Bytes(), int64(0))
	f.Add(good.Bytes(), int64(100))
	f.Add(append(append([]byte{}, good.Bytes()[:32]...), 0xff, 0xff, 0xff, 0xff), int64(0))
	f.Fuzz(func(t *testing.T, manifest []byte, skip int64) {
		if skip < 0 {
			skip = -(skip + 1)
		}
		var declared int64
		for m := manifest; len(m) >= dedupRecordSize; m = m[dedupRecordSize:] {
			declared += int64(uint32(m[32])<<24 | uint32(m[33])<<16 | uint32(m[34])<<8 | uint32(m[35]))
		}
		r := &dedupReader{bucket: "fuzzdedup", manifest: bytes.NewReader(manifest), skip: skip}
		n, _ := io.Copy(io.Discard, r)
		if n > declared {
			t.Fatalf("read %d bytes from a manifest declaring %d", n, declared)
		}
	})
}

// Decode malformed peer requests without panicking.
func FuzzInternodeDecode(f *testing.F) {
	fi := FileInfo{Volume: "bucket", Name: "object", VersionID: "v1", Metadata: map[string]string{"etag": "x"}}
	seed, err := fi.MarshalMsg(nil)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	var gobSeed bytes.Buffer
	if err = gob.NewEncoder(&gobSeed).Encode(listPathOptions{Bucket: "bucket", Prefix: "p/", Limit: 10}); err != nil {
		f.Fatal(err)
	}
	f.Add(gobSeed.Bytes())
	f.Fuzz(func(t *testing.T, data []byte) {
		var one FileInfo
		_ = msgp.Decode(bytes.NewReader(data), &one)
		dec := msgp.NewReader(bytes.NewReader(data))
		for i := 0; i < 4; i++ {
			var v FileInfo
			if v.DecodeMsg(dec) != nil {
				break
			}
		}
		var mc metacache
		_ = msgp.Decode(bytes.NewReader(data), &mc)
		var (
			filter activityFilter
			bloom  bloomFilterRequest
			opts   listPathOptions
			rules  event.RulesMap
			update serverUpdateInfo
		)
		for _, v := range []interface{}{&filter, &bloom, &opts, &rules, &update} {
			_ = gob.NewDecoder(bytes.NewReader(data)).Decode(v)
		}
	})
}
