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
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	humanize "github.com/dustin/go-humanize"
	xhttp "github.com/obstor/obstor/cmd/http"
	"github.com/obstor/obstor/pkg/auth"
	"github.com/zeebo/xxh3"
)

const (
	amzChecksumPrefix       = "x-amz-checksum-"
	amzChecksumMode         = "x-amz-checksum-mode"
	amzChecksumType         = "x-amz-checksum-type"
	amzSDKChecksumAlgorithm = "x-amz-sdk-checksum-algorithm"
	amzTrailer              = "x-amz-trailer"
	amzTrailerSignature     = "x-amz-trailer-signature"

	// Payload markers for aws-chunked uploads with trailers.
	streamingContentSHA256Trailer = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	unsignedPayloadTrailer        = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	signV4TrailerAlgorithm        = "AWS4-HMAC-SHA256-TRAILER"

	// Original checksum metadata as "<algorithm>:<base64 digest>".
	checksumMetaKey = ReservedMetadataPrefix + "checksum"
)

// checksumAlgorithms maps x-amz-checksum-* suffixes to hashes.
var checksumAlgorithms = map[string]func() hash.Hash{
	"crc32":     func() hash.Hash { return crc32.NewIEEE() },
	"crc32c":    func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"crc64nvme": func() hash.Hash { return crc64.New(crc64NVMETable) },
	"sha1":      sha1.New,
	"sha256":    sha256.New,
	// Additional checksum algorithms supported by Obstor SDKs.
	"md5":       md5.New,
	"sha512":    sha512.New,
	"xxhash64":  func() hash.Hash { return xxhash.New() },
	"xxhash3":   func() hash.Hash { return xxh3.New() },
	"xxhash128": func() hash.Hash { return xxh3.New128() },
}

var crc64NVMETable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// ChecksumMismatch means computed and supplied digests differ.
type ChecksumMismatch struct{ Algorithm string }

func (e ChecksumMismatch) Error() string {
	return "The " + strings.ToUpper(e.Algorithm) + " you specified did not match the calculated checksum."
}

// InvalidChecksum covers malformed or conflicting checksums.
type InvalidChecksum struct{ Reason string }

func (e InvalidChecksum) Error() string { return e.Reason }

// trailerSource exposes trailers after the body is drained.
type trailerSource interface {
	trailer(name string) (string, bool)
}

// requestChecksum reads a checksum header or trailer declaration.
func requestChecksum(h http.Header) (algo, value string, inTrailer bool, err error) {
	for key, v := range h {
		name, ok := strings.CutPrefix(strings.ToLower(key), amzChecksumPrefix)
		if !ok || name == "mode" || name == "type" || name == "algorithm" {
			continue
		}
		if checksumAlgorithms[name] == nil {
			// Reject unsupported checksum algorithms.
			return "", "", false, InvalidChecksum{"Checksum algorithm " + name + " is not supported."}
		}
		if algo != "" || len(v) != 1 {
			return "", "", false, InvalidChecksum{"Expecting a single x-amz-checksum- header."}
		}
		algo, value = name, v[0]
	}
	for _, name := range strings.Split(strings.ToLower(strings.Join(h.Values(amzTrailer), ",")), ",") {
		name = strings.TrimPrefix(strings.TrimSpace(name), amzChecksumPrefix)
		if _, ok := checksumAlgorithms[name]; !ok {
			continue
		}
		if algo != "" {
			return "", "", false, InvalidChecksum{"Expecting a single x-amz-checksum- header or trailer."}
		}
		algo, inTrailer = name, true
	}
	if algo == "" {
		return "", "", false, nil
	}
	if want := h.Get(amzSDKChecksumAlgorithm); want != "" && !strings.EqualFold(want, algo) {
		return "", "", false, InvalidChecksum{"x-amz-sdk-checksum-algorithm does not match the checksum sent."}
	}
	if !inTrailer && !validChecksumValue(algo, value) {
		return "", "", false, InvalidChecksum{"Value for x-amz-checksum-" + algo + " header is invalid."}
	}
	return algo, value, inTrailer, nil
}

// validChecksumValue checks base64 encoding and digest size for algo.
func validChecksumValue(algo, value string) bool {
	raw, err := base64.StdEncoding.DecodeString(value)
	return err == nil && len(raw) == checksumAlgorithms[algo]().Size()
}

// isUnsignedTrailerRequest detects unsigned uploads with trailers.
func isUnsignedTrailerRequest(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get(xhttp.AmzContentSha256) == unsignedPayloadTrailer
}

// checksumReader verifies checksums before returning final bytes.
type checksumReader struct {
	src   io.Reader
	h     hash.Hash
	algo  string
	want  func() (string, bool) // called after draining src to make trailers available
	size  int64
	n     int64
	final error
	// stored may be set by the compression goroutine.
	stored atomic.Pointer[string]
}

func (c *checksumReader) Read(p []byte) (int, error) {
	if c.final != nil {
		return 0, c.final
	}
	n, err := c.src.Read(p)
	if c.h != nil {
		c.h.Write(p[:n])
	}
	c.n += int64(n)
	if err == nil && c.size >= 0 && c.n >= c.size {
		// Check EOF before returning bytes at the declared length.
		var b [1]byte
		for err == nil {
			var extra int
			if extra, err = c.src.Read(b[:]); extra > 0 {
				err = IncompleteBody{}
			}
		}
	}
	if err == nil {
		return n, nil
	}
	if err == io.EOF {
		err = c.verify()
	}
	c.final = err
	if err != io.EOF {
		// Withhold final bytes so io.ReadFull returns the error.
		return 0, err
	}
	return n, err
}

// verify compares and stores the client checksum.
func (c *checksumReader) verify() error {
	if c.size >= 0 && c.n != c.size {
		return IncompleteBody{}
	}
	if c.h == nil {
		return io.EOF
	}
	want, ok := c.want()
	if !ok || !validChecksumValue(c.algo, want) {
		return InvalidChecksum{"Value for x-amz-checksum-" + c.algo + " trailer is missing or invalid."}
	}
	if got := base64.StdEncoding.EncodeToString(c.h.Sum(nil)); got != want {
		return ChecksumMismatch{c.algo}
	}
	v := c.algo + ":" + want
	c.stored.Store(&v)
	return io.EOF
}

// checksumBody wraps uploads with checksum verification.
func checksumBody(r *http.Request, body io.Reader, size int64, meta map[string]string) (io.Reader, error) {
	if _, decoded := body.(trailerSource); !decoded && isUnsignedTrailerRequest(r) {
		body = &trailerChunkedReader{reader: bufio.NewReader(body)}
	}
	algo, value, inTrailer, err := requestChecksum(r.Header)
	if err != nil {
		return nil, err
	}
	if algo == "" {
		if _, decoded := body.(trailerSource); decoded {
			// Finish reading chunk and trailer framing even without a checksum.
			return &checksumReader{src: body, size: size}, nil
		}
		return body, nil
	}
	c := &checksumReader{src: body, h: checksumAlgorithms[algo](), algo: algo, size: size}
	c.want = func() (string, bool) { return value, true }
	if !inTrailer && meta != nil {
		// Record header checksums before starting reader goroutines.
		meta[checksumMetaKey] = algo + ":" + value
	}
	if inTrailer {
		src, ok := body.(trailerSource)
		if !ok {
			return nil, InvalidChecksum{"x-amz-trailer needs an aws-chunked payload."}
		}
		c.want = func() (string, bool) { return src.trailer(amzChecksumPrefix + algo) }
	}
	if size == 0 {
		// Verify empty bodies eagerly because callers may skip reads.
		if _, err := c.Read(make([]byte, 1)); err != io.EOF {
			return nil, err
		}
	}
	return c, nil
}

// verifyBodyChecksum verifies small bodies and restores them.
func verifyBodyChecksum(r *http.Request) error {
	algo, value, inTrailer, err := requestChecksum(r.Header)
	if err != nil || algo == "" {
		return err
	}
	if inTrailer {
		return InvalidChecksum{"Trailing checksums are accepted on object uploads only."}
	}
	const maxBody = 4 * humanize.MiByte
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(body) > maxBody {
		return errDataTooLarge
	}
	h := checksumAlgorithms[algo]()
	h.Write(body)
	if base64.StdEncoding.EncodeToString(h.Sum(nil)) != value {
		return ChecksumMismatch{algo}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

// objectChecksum returns an object's stored client checksum.
func objectChecksum(oi ObjectInfo) (algo, value string, ok bool) {
	algo, value, ok = strings.Cut(oi.UserDefined[checksumMetaKey], ":")
	return algo, value, ok && checksumAlgorithms[algo] != nil
}

// setChecksumHeaders adds the stored whole-object checksum.
func setChecksumHeaders(w http.ResponseWriter, oi ObjectInfo) {
	// TODO: Store part checksums to support multipart checksum responses.
	if algo, value, ok := objectChecksum(oi); ok {
		w.Header().Set(amzChecksumPrefix+algo, value)
		w.Header().Set(amzChecksumType, "FULL_OBJECT")
	}
}

// checksumModeEnabled reports whether checksum mode was requested.
func checksumModeEnabled(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get(amzChecksumMode), "ENABLED")
}

// trailerChunkedReader decodes aws-chunked bodies with trailers.
type trailerChunkedReader struct {
	reader *bufio.Reader

	// Set for signed uploads.
	signed    bool
	cred      auth.Credentials
	signature string // previous chunk signature, or seed signature for first chunk
	region    string
	date      time.Time
	chunkSum  hash.Hash
	chunkSig  string

	remain   int64 // bytes remaining in current chunk
	inChunk  bool
	trailers map[string]string
	err      error
}

// newSignedTrailerReader verifies the seed before reading chunks.
func newSignedTrailerReader(r *http.Request) (io.ReadCloser, APIErrorCode) {
	cred, seed, region, date, errCode := calculateSeedSignature(r)
	if errCode != ErrNone {
		return nil, errCode
	}
	return &trailerChunkedReader{
		reader: bufio.NewReader(r.Body), signed: true, cred: cred, signature: seed,
		region: region, date: date, chunkSum: sha256.New(),
	}, ErrNone
}

func (t *trailerChunkedReader) Close() error { return nil }

func (t *trailerChunkedReader) trailer(name string) (string, bool) {
	v, ok := t.trailers[name]
	return v, ok && t.err == io.EOF
}

func (t *trailerChunkedReader) Read(p []byte) (n int, err error) {
	if t.err != nil {
		return 0, t.err
	}
	defer func() {
		if err == io.EOF && t.err == nil {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			t.err = err
		}
	}()
	for t.remain == 0 {
		if t.inChunk {
			if err = t.endChunk(); err != nil {
				return 0, err
			}
		}
		size, err := t.chunkHeader()
		if err != nil {
			return 0, err
		}
		if size == 0 {
			if err = t.finish(); err != nil {
				return 0, err
			}
			t.err = io.EOF
			return 0, io.EOF
		}
		t.remain, t.inChunk = size, true
	}
	if int64(len(p)) > t.remain {
		p = p[:t.remain]
	}
	n, err = t.reader.Read(p)
	t.remain -= int64(n)
	if t.signed {
		t.chunkSum.Write(p[:n])
	}
	if t.remain == 0 && err == nil {
		// Verify the chunk before returning its final bytes.
		if err = t.endChunk(); err != nil {
			return 0, err
		}
	}
	return n, err
}

// line reads a line up to 4 KiB terminated by LF or CRLF.
func (t *trailerChunkedReader) line() (string, error) {
	buf, err := t.reader.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		return "", errLineTooLong
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(buf), "\r\n"), nil
}

// chunkHeader parses "<hex size>[;chunk-signature=<hex>]".
func (t *trailerChunkedReader) chunkHeader() (int64, error) {
	line, err := t.line()
	if err != nil {
		return 0, err
	}
	hexSize, ext, _ := strings.Cut(line, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(hexSize), 16, 64)
	if err != nil || size < 0 {
		return 0, errMalformedEncoding
	}
	if t.signed {
		sig, ok := strings.CutPrefix(ext, "chunk-signature=")
		if !ok {
			return 0, errMalformedEncoding
		}
		t.chunkSig = strings.TrimSpace(sig)
		if size == 0 {
			return 0, t.verifyChunk()
		}
	}
	return size, nil
}

// endChunk consumes CRLF and verifies the chunk signature.
func (t *trailerChunkedReader) endChunk() error {
	t.inChunk = false
	if line, err := t.line(); err != nil || line != "" {
		if err == nil {
			err = errMalformedEncoding
		}
		return err
	}
	if t.signed {
		return t.verifyChunk()
	}
	return nil
}

func (t *trailerChunkedReader) verifyChunk() error {
	want := getChunkSignature(t.cred, t.signature, t.region, t.date, hex.EncodeToString(t.chunkSum.Sum(nil)))
	if !compareSignatureV4(t.chunkSig, want) {
		return errSignatureMismatch
	}
	t.signature = want
	t.chunkSum.Reset()
	return nil
}

// finish reads trailers and checks their signature if signed.
func (t *trailerChunkedReader) finish() error {
	t.trailers = map[string]string{}
	var canonical strings.Builder
	for lines := 0; lines < 16; lines++ {
		line, err := t.line()
		switch {
		case err == io.EOF, err == nil && line == "" && !t.signed:
			if t.signed {
				// Require x-amz-trailer-signature for signed uploads.
				return errSignatureMismatch
			}
			return nil
		case err != nil:
			return err
		case line == "":
			// Allow a blank line before the trailer signature for some clients.
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return errMalformedEncoding
		}
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if name == amzTrailerSignature {
			return t.verifyTrailer(canonical.String(), value)
		}
		t.trailers[name] = value
		canonical.WriteString(name + ":" + value + "\n")
	}
	return errMalformedEncoding
}

func (t *trailerChunkedReader) verifyTrailer(canonical, got string) error {
	sum := sha256.Sum256([]byte(canonical))
	stringToSign := signV4TrailerAlgorithm + "\n" +
		t.date.Format(iso8601Format) + "\n" +
		getScope(t.date, t.region) + "\n" +
		t.signature + "\n" +
		hex.EncodeToString(sum[:])
	want := getSignature(getSigningKey(t.cred.SecretKey, t.date, t.region, serviceS3), stringToSign)
	if !compareSignatureV4(got, want) {
		return errSignatureMismatch
	}
	return nil
}

// trailingChecksum returns the verified trailer checksum hook.
func trailingChecksum(body io.Reader) func() string {
	c, ok := body.(*checksumReader)
	if !ok {
		return nil
	}
	return func() string {
		if v := c.stored.Load(); v != nil {
			return *v
		}
		return ""
	}
}
