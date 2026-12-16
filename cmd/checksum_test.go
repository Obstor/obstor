/*
 * Obstor Cloud Storage, (C) 2026 Obstor, Inc.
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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/obstor/obstor/pkg/auth"
)

// Known digests for the check string "123456789".
func TestChecksumAlgorithms(t *testing.T) {
	if got := crc64.Checksum([]byte("123456789"), crc64NVMETable); got != 0xAE8B14860A799888 {
		t.Fatalf("CRC64NVME = %#x", got)
	}
	want := map[string]string{
		"crc32":     "cbf43926",
		"crc32c":    "e3069283",
		"crc64nvme": "ae8b14860a799888",
		"md5":       "25f9e794323b453885f5181f1b624d0b",
		"sha1":      "f7c3bc1d808e04732adf679965ccc34ca7ae3441",
		"sha256":    "15e2b0d3c33891ebb0f1ef609ec419420c20e320ce94c65fbc8c3312448eb225",
	}
	for name, newHash := range checksumAlgorithms {
		h := newHash()
		h.Write([]byte("123456789"))
		if want[name] == "" {
			continue
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != want[name] {
			t.Errorf("%s = %s, want %s", name, got, want[name])
		}
	}
}

func crc32cBase64(data []byte) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
	return base64.StdEncoding.EncodeToString(b[:])
}

// checksumTestRequest signs a request with custom payload headers.
func checksumTestRequest(t *testing.T, method, url string, body []byte, payload string, headers map[string]string, cred auth.Credentials) *http.Request {
	t.Helper()
	req, err := newTestRequest(method, url, int64(len(body)), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Del("Content-Md5")
	if payload != "" {
		req.Header.Set("x-amz-content-sha256", payload)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if err = signRequestV4(req, cred.AccessKey, cred.SecretKey); err != nil {
		t.Fatal(err)
	}
	return req
}

func checksumTestDo(apiRouter http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	apiRouter.ServeHTTP(rec, req)
	return rec
}

// unsignedTrailerBody writes two unsigned chunks and a trailer.
func unsignedTrailerBody(data []byte, trailer string) []byte {
	var b bytes.Buffer
	half := len(data) / 2
	for _, chunk := range [][]byte{data[:half], data[half:]} {
		fmt.Fprintf(&b, "%x\r\n%s\r\n", len(chunk), chunk)
	}
	fmt.Fprintf(&b, "0\r\n%s\r\n\r\n", trailer)
	return b.Bytes()
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// signedTrailerRequest builds a signed upload with a checksum trailer.
func signedTrailerRequest(t *testing.T, url string, data []byte, checksum string, breakTrailerSig bool, cred auth.Credentials) *http.Request {
	t.Helper()
	// Sign request headers before writing the signed body.
	req := checksumTestRequest(t, http.MethodPut, url, nil, streamingContentSHA256Trailer, map[string]string{
		"x-amz-decoded-content-length": fmt.Sprint(len(data)),
		"x-amz-trailer":                "x-amz-checksum-crc32c",
		"Content-Encoding":             "aws-chunked",
	}, cred)
	auth := req.Header.Get("Authorization")
	prev := auth[strings.LastIndex(auth, "Signature=")+len("Signature="):]
	date := req.Header.Get("x-amz-date")
	scope := date[:8] + "/" + globalServerRegion + "/s3/aws4_request"
	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+cred.SecretKey), date[:8]), globalServerRegion), "s3"), "aws4_request")
	sign := func(algo, hashed string, middle string) string {
		prev = hex.EncodeToString(hmacSHA256(key, algo+"\n"+date+"\n"+scope+"\n"+prev+"\n"+middle+hashed))
		return prev
	}
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

	var b bytes.Buffer
	half := len(data) / 2
	for _, chunk := range [][]byte{data[:half], data[half:], nil} {
		fmt.Fprintf(&b, "%x;chunk-signature=%s\r\n", len(chunk), sign("AWS4-HMAC-SHA256-PAYLOAD", sum(chunk), emptySHA256+"\n"))
		if len(chunk) > 0 {
			b.Write(chunk)
			b.WriteString("\r\n")
		}
	}
	trailerSig := sign("AWS4-HMAC-SHA256-TRAILER", sum([]byte("x-amz-checksum-crc32c:"+checksum+"\n")), "")
	if breakTrailerSig {
		trailerSig = strings.Repeat("0", 64)
	}
	fmt.Fprintf(&b, "x-amz-checksum-crc32c:%s\r\nx-amz-trailer-signature:%s\r\n\r\n", checksum, trailerSig)

	req.Body = http.NoBody
	req.Body = readCloser{bytes.NewReader(b.Bytes())}
	req.ContentLength = int64(b.Len())
	return req
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

func TestChecksumPutObject(t *testing.T) {
	ExecObjectLayerAPITest(t, testChecksumPutObject, []string{"PutObject", "HeadObject", "GetObject", "CopyObject", "DeleteMultipleObjects"})
}

func testChecksumPutObject(obj ObjectLayer, instanceType, bucketName string, apiRouter http.Handler, cred auth.Credentials, t *testing.T) {
	data := bytes.Repeat([]byte("obstor checksum "), 5000)
	good := crc32cBase64(data)
	bad := crc32cBase64([]byte("something else"))

	head := func(object string) http.Header {
		t.Helper()
		req := checksumTestRequest(t, http.MethodHead, getHeadObjectURL("", bucketName, object), nil, "", map[string]string{"x-amz-checksum-mode": "ENABLED"}, cred)
		rec := checksumTestDo(apiRouter, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: HEAD %s = %d", instanceType, object, rec.Code)
		}
		return rec.Header()
	}
	expectError := func(what string, rec *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if rec.Code != status || !strings.Contains(rec.Body.String(), "<Code>"+code+"</Code>") {
			t.Fatalf("%s: %s = %d %s, want %d %s", instanceType, what, rec.Code, rec.Body.String(), status, code)
		}
	}
	missing := func(object string) {
		t.Helper()
		if _, err := obj.GetObjectInfo(GlobalContext, bucketName, object, ObjectOptions{}); err == nil {
			t.Fatalf("%s: %s was stored", instanceType, object)
		}
	}

	// Reject mismatches and return verified checksums.
	rec := checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "bad-header"), data, "",
		map[string]string{"x-amz-checksum-crc32c": bad}, cred))
	expectError("PUT with wrong x-amz-checksum-crc32c", rec, http.StatusBadRequest, "BadDigest")
	missing("bad-header")

	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "good-header"), data, "",
		map[string]string{"x-amz-checksum-crc32c": good, "x-amz-sdk-checksum-algorithm": "CRC32C"}, cred))
	if rec.Code != http.StatusOK || rec.Header().Get("x-amz-checksum-crc32c") != good {
		t.Fatalf("%s: PUT with right checksum = %d %s, checksum header %q", instanceType, rec.Code, rec.Body.String(), rec.Header().Get("x-amz-checksum-crc32c"))
	}
	if h := head("good-header"); h.Get("x-amz-checksum-crc32c") != good || h.Get("x-amz-checksum-type") != "FULL_OBJECT" {
		t.Fatalf("%s: HEAD checksum headers = %q %q", instanceType, h.Get("x-amz-checksum-crc32c"), h.Get("x-amz-checksum-type"))
	}
	for k := range head("good-header") {
		if strings.HasPrefix(strings.ToLower(k), ReservedMetadataPrefixLower) {
			t.Fatalf("%s: internal key %s leaked", instanceType, k)
		}
	}

	// Send checksums only for full reads with checksum mode enabled.
	req := checksumTestRequest(t, http.MethodGet, getGetObjectURL("", bucketName, "good-header"), nil, "",
		map[string]string{"x-amz-checksum-mode": "ENABLED", "Range": "bytes=0-9"}, cred)
	if rec = checksumTestDo(apiRouter, req); rec.Code != http.StatusPartialContent || rec.Header().Get("x-amz-checksum-crc32c") != "" {
		t.Fatalf("%s: ranged GET = %d, checksum %q", instanceType, rec.Code, rec.Header().Get("x-amz-checksum-crc32c"))
	}

	// Reject malformed or duplicate checksum headers.
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "malformed"), data, "",
		map[string]string{"x-amz-checksum-crc32c": "not base64"}, cred))
	expectError("PUT with malformed checksum", rec, http.StatusBadRequest, "InvalidRequest")
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "unknown"), data, "",
		map[string]string{"x-amz-checksum-blake9": good}, cred))
	expectError("PUT with unknown checksum algorithm", rec, http.StatusBadRequest, "InvalidRequest")
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "two"), data, "",
		map[string]string{"x-amz-checksum-crc32c": good, "x-amz-checksum-crc32": good}, cred))
	expectError("PUT with two checksums", rec, http.StatusBadRequest, "InvalidRequest")

	// Unsigned trailer upload.
	trailerHeaders := map[string]string{
		"x-amz-decoded-content-length": fmt.Sprint(len(data)),
		"x-amz-trailer":                "x-amz-checksum-crc32c",
		"Content-Encoding":             "aws-chunked",
	}
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "good-trailer"),
		unsignedTrailerBody(data, "x-amz-checksum-crc32c:"+good), unsignedPayloadTrailer, trailerHeaders, cred))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: unsigned trailer PUT = %d %s", instanceType, rec.Code, rec.Body.String())
	}
	if h := head("good-trailer"); h.Get("x-amz-checksum-crc32c") != good || h.Get("Content-Length") != fmt.Sprint(len(data)) {
		t.Fatalf("%s: HEAD after trailer PUT: checksum %q, length %s", instanceType, h.Get("x-amz-checksum-crc32c"), h.Get("Content-Length"))
	}
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodGet, getGetObjectURL("", bucketName, "good-trailer"), nil, "", nil, cred))
	if !bytes.Equal(rec.Body.Bytes(), data) {
		t.Fatalf("%s: trailer upload did not round trip, got %d bytes", instanceType, rec.Body.Len())
	}

	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "bad-trailer"),
		unsignedTrailerBody(data, "x-amz-checksum-crc32c:"+bad), unsignedPayloadTrailer, trailerHeaders, cred))
	expectError("unsigned trailer PUT with wrong checksum", rec, http.StatusBadRequest, "BadDigest")
	missing("bad-trailer")

	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "no-trailer"),
		unsignedTrailerBody(data, "x-other:1"), unsignedPayloadTrailer, trailerHeaders, cred))
	expectError("unsigned trailer PUT without the announced trailer", rec, http.StatusBadRequest, "InvalidRequest")
	missing("no-trailer")

	// Signed trailer upload.
	rec = checksumTestDo(apiRouter, signedTrailerRequest(t, getPutObjectURL("", bucketName, "signed-trailer"), data, good, false, cred))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: signed trailer PUT = %d %s", instanceType, rec.Code, rec.Body.String())
	}
	if h := head("signed-trailer"); h.Get("x-amz-checksum-crc32c") != good {
		t.Fatalf("%s: HEAD after signed trailer PUT: checksum %q", instanceType, h.Get("x-amz-checksum-crc32c"))
	}
	rec = checksumTestDo(apiRouter, signedTrailerRequest(t, getPutObjectURL("", bucketName, "forged-trailer"), data, good, true, cred))
	expectError("signed trailer PUT with bad trailer signature", rec, http.StatusForbidden, "SignatureDoesNotMatch")
	missing("forged-trailer")
	rec = checksumTestDo(apiRouter, signedTrailerRequest(t, getPutObjectURL("", bucketName, "signed-bad-sum"), data, bad, false, cred))
	expectError("signed trailer PUT with wrong checksum", rec, http.StatusBadRequest, "BadDigest")
	missing("signed-bad-sum")

	// Verify original upload bytes when compression is enabled.
	globalCompressConfigMu.Lock()
	oldCompress := globalCompressConfig
	globalCompressConfig.Enabled = true
	globalCompressConfigMu.Unlock()
	defer func() {
		globalCompressConfigMu.Lock()
		globalCompressConfig = oldCompress
		globalCompressConfigMu.Unlock()
	}()
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "compressed"),
		unsignedTrailerBody(data, "x-amz-checksum-crc32c:"+good), unsignedPayloadTrailer, trailerHeaders, cred))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: compressed trailer PUT = %d %s", instanceType, rec.Code, rec.Body.String())
	}
	if oi, err := obj.GetObjectInfo(GlobalContext, bucketName, "compressed", ObjectOptions{}); err != nil || !oi.IsCompressed() || oi.Size >= int64(len(data)) {
		t.Fatalf("%s: object was not stored compressed: %v size %d", instanceType, err, oi.Size)
	}
	if h := head("compressed"); h.Get("x-amz-checksum-crc32c") != good {
		t.Fatalf("%s: compressed object checksum %q", instanceType, h.Get("x-amz-checksum-crc32c"))
	}
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodGet, getGetObjectURL("", bucketName, "compressed"), nil, "", nil, cred))
	if !bytes.Equal(rec.Body.Bytes(), data) {
		t.Fatalf("%s: compressed upload did not round trip, got %d bytes", instanceType, rec.Body.Len())
	}
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "compressed-bad"), data, "",
		map[string]string{"x-amz-checksum-crc32c": bad}, cred))
	expectError("compressed PUT with wrong checksum", rec, http.StatusBadRequest, "BadDigest")
	missing("compressed-bad")

	// Preserve the source checksum on copy.
	req = checksumTestRequest(t, http.MethodPut, getPutObjectURL("", bucketName, "copied"), nil, "",
		map[string]string{"x-amz-copy-source": "/" + bucketName + "/good-header"}, cred)
	if rec = checksumTestDo(apiRouter, req); rec.Code != http.StatusOK {
		t.Fatalf("%s: copy = %d %s", instanceType, rec.Code, rec.Body.String())
	}
	if h := head("copied"); h.Get("x-amz-checksum-crc32c") != good {
		t.Fatalf("%s: copy lost the checksum: %q", instanceType, h.Get("x-amz-checksum-crc32c"))
	}

	// A mismatched checksum blocks the whole bulk delete.
	del := []byte(`<Delete><Object><Key>good-header</Key></Object></Delete>`)
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPost, getMultiDeleteObjectURL("", bucketName), del, "",
		map[string]string{"x-amz-checksum-crc32c": bad}, cred))
	expectError("bulk delete with wrong checksum", rec, http.StatusBadRequest, "BadDigest")
	if _, err := obj.GetObjectInfo(GlobalContext, bucketName, "good-header", ObjectOptions{}); err != nil {
		t.Fatalf("%s: bulk delete with wrong checksum removed the object: %v", instanceType, err)
	}
	rec = checksumTestDo(apiRouter, checksumTestRequest(t, http.MethodPost, getMultiDeleteObjectURL("", bucketName), del, "",
		map[string]string{"x-amz-checksum-crc32c": crc32cBase64(del)}, cred))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: bulk delete with right checksum = %d %s", instanceType, rec.Code, rec.Body.String())
	}
	missing("good-header")
}

// Report checksum errors on the final read at the declared size.
func TestChecksumReaderStopsAtSize(t *testing.T) {
	data := []byte("0123456789")
	req := httptest.NewRequest(http.MethodPut, "/b/o", nil)
	req.Header.Set("x-amz-checksum-crc32c", crc32cBase64([]byte("other")))
	r, err := checksumBody(req, bytes.NewReader(data), int64(len(data)), nil)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(data))
	if _, err = r.Read(buf); err == nil {
		t.Fatal("the read that delivers the last byte did not report the mismatch")
	}
	if _, ok := err.(ChecksumMismatch); !ok {
		t.Fatalf("err = %v", err)
	}
}

func TestChecksumPostPolicy(t *testing.T) {
	ExecObjectLayerTest(t, testChecksumPostPolicy)
}

// Verify and return the checksum on a POST form upload.
func testChecksumPostPolicy(obj ObjectLayer, instanceType string, t TestErrHandler) {
	if err := newTestConfig(globalObstorDefaultRegion, obj); err != nil {
		t.Fatal(err)
	}
	bucket := getRandomBucketName()
	apiRouter := initTestAPIEndPoints(obj, []string{"PostPolicy"})
	if err := obj.MakeBucketWithLocation(context.Background(), bucket, BucketOptions{}); err != nil {
		t.Fatal(err)
	}
	cred := globalActiveCred
	data := []byte("post upload body")
	sum := crc32.ChecksumIEEE(data)
	good := base64.StdEncoding.EncodeToString([]byte{byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum)})
	post := func(object, value string) *httptest.ResponseRecorder {
		now := UTCNow()
		policy := buildGenericPolicy(now, cred.AccessKey, globalObstorDefaultRegion, bucket, object, false)
		policy = bytes.Replace(policy, []byte(`"conditions":[`), []byte(`"conditions":[["eq", "$x-amz-checksum-crc32", "`+value+`"], `), 1)
		req, err := newPostRequestV4Generic("", bucket, object, data, cred.AccessKey, cred.SecretKey, globalObstorDefaultRegion, now, policy,
			map[string]string{"x-amz-checksum-crc32": value}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		apiRouter.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("bad", "AAAAAA=="); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "BadDigest") {
		t.Fatalf("%s: wrong checksum field: status %d body %s", instanceType, rec.Code, rec.Body.String())
	}
	if _, err := obj.GetObjectInfo(context.Background(), bucket, "bad/upload.txt", ObjectOptions{}); err == nil {
		t.Fatalf("%s: object stored despite a wrong checksum", instanceType)
	}
	rec := post("good", good)
	if rec.Code != http.StatusNoContent || rec.Header().Get("x-amz-checksum-crc32") != good {
		t.Fatalf("%s: right checksum field: status %d checksum %q body %s", instanceType, rec.Code, rec.Header().Get("x-amz-checksum-crc32"), rec.Body.String())
	}
}
