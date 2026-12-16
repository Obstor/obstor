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

package sftp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	obstor "github.com/obstor/obstor/cmd"
	"github.com/obstor/obstor/pkg/event"
	"github.com/obstor/obstor/pkg/hash"
	xsftp "github.com/pkg/sftp"
)

// 5GB file max for uploads
const sftpMaxFileSize = 5 << 30

// Records SFTP mutations
var recordActivity = obstor.RecordActivity

// sftpNotify sends bucket notifications and is replaceable in tests.
var sftpNotify = obstor.SFTPNotify

// sftp.FileReader, sftp.FileWriter, sftp.FileCmder, sftp.FileLister.
type sftpDriver struct {
	accessKey  string
	remoteIP   string
	openWrites atomic.Int64 // uploads in progress for this session
}

// sftpMaxOpenWrites caps uploads per session.
const sftpMaxOpenWrites = 32

// sftpRecheckInterval sets access check frequency.
var sftpRecheckInterval = 30 * time.Second

// accessGate checks access at most once per interval.
type accessGate struct {
	mu    sync.Mutex
	check func() error
	next  time.Time
}

func (g *accessGate) allowed() error {
	if g == nil || g.check == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now := time.Now(); now.After(g.next) {
		if err := g.check(); err != nil {
			return os.ErrPermission
		}
		g.next = now.Add(sftpRecheckInterval)
	}
	return nil
}

// gate creates recurring access checks for an open file.
func (d *sftpDriver) gate(bucket, object string, action obstor.SFTPAction) *accessGate {
	return &accessGate{
		next:  time.Now().Add(sftpRecheckInterval),
		check: func() error { return obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, object, action) },
	}
}

func newSFTPDriver(accessKey string) *sftpDriver {
	return &sftpDriver{accessKey: accessKey}
}

// actualSize prefers logical size and falls back to stored size.
func actualSize(oi obstor.ObjectInfo) int64 {
	if size, err := oi.GetActualSize(); err == nil {
		return size
	}
	return oi.Size
}

// Split an SFTP path into bucket and object key.
func parseSFTPPath(p string) (bucket, object string) {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", ""
	}
	parts := strings.SplitN(p, "/", 2)
	bucket = parts[0]
	if len(parts) > 1 {
		object = parts[1]
	}
	return
}

func (d *sftpDriver) getObjectLayer() (obstor.ObjectLayer, error) {
	objAPI := obstor.NewObjectLayerFn()
	if objAPI == nil {
		return nil, fmt.Errorf("object layer not initialized")
	}
	return objAPI, nil
}

// Fileread implements sftp.FileReader.
func (d *sftpDriver) Fileread(r *xsftp.Request) (io.ReaderAt, error) {
	bucket, object := parseSFTPPath(r.Filepath)
	if bucket == "" || object == "" {
		return nil, os.ErrInvalid
	}
	if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, object, obstor.SFTPActionGetObject); err != nil {
		return nil, os.ErrPermission
	}

	objAPI, err := d.getObjectLayer()
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	oi, err := objAPI.GetObjectInfo(ctx, bucket, object, obstor.ObjectOptions{})
	if err != nil {
		return nil, sftpErrorMap(err)
	}

	// Use logical size for objects with storage encoding.
	size, err := oi.GetActualSize()
	if err != nil {
		return nil, sftpErrorMap(err)
	}
	sftpNotify(event.ObjectAccessedGet, bucket, oi, d.accessKey, d.remoteIP)
	return &rangeReaderAt{
		size: size,
		gate: d.gate(bucket, object, obstor.SFTPActionGetObject),
		open: func(off int64) (io.ReadCloser, error) {
			var rs *obstor.HTTPRangeSpec
			if off > 0 {
				rs = &obstor.HTTPRangeSpec{Start: off, End: -1}
			}
			gr, gerr := objAPI.GetObjectNInfo(ctx, bucket, object, rs, nil, obstor.ReadLock, obstor.ObjectOptions{})
			if gerr != nil {
				return nil, sftpErrorMap(gerr)
			}
			return gr, nil
		},
	}, nil
}

// Filewrite implements sftp.FileWriter.
func (d *sftpDriver) Filewrite(r *xsftp.Request) (io.WriterAt, error) {
	bucket, object := parseSFTPPath(r.Filepath)
	if bucket == "" || object == "" {
		return nil, os.ErrInvalid
	}
	if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, object, obstor.SFTPActionPutObject); err != nil {
		return nil, os.ErrPermission
	}

	objAPI, err := d.getObjectLayer()
	if err != nil {
		return nil, err
	}

	// Honor exclusive create and reject append.
	flags := r.Pflags()
	if flags.Append {
		return nil, fmt.Errorf("append is not supported")
	}
	if flags.Excl {
		if _, err := objAPI.GetObjectInfo(context.Background(), bucket, object, obstor.ObjectOptions{}); err == nil {
			return nil, os.ErrExist
		}
	}
	opts, err := obstor.SFTPObjectOptions(bucket, true)
	if err != nil {
		return nil, os.ErrPermission
	}
	if err := obstor.SFTPCheckQuota(bucket, 0); err != nil {
		return nil, sftpErrorMap(err)
	}
	if d.openWrites.Add(1) > sftpMaxOpenWrites {
		d.openWrites.Add(-1)
		return nil, fmt.Errorf("too many open uploads")
	}

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer d.openWrites.Add(-1)
		hashReader, herr := hash.NewReader(&quotaReader{r: pr, bucket: bucket}, -1, "", "", -1)
		if herr != nil {
			_ = pr.CloseWithError(herr)
			done <- herr
			return
		}
		oi, perr := objAPI.PutObject(context.Background(), bucket, object, obstor.NewPutObjReader(hashReader), opts)
		_ = pr.CloseWithError(perr)
		if perr == nil {
			sftpNotify(event.ObjectCreatedPut, bucket, oi, d.accessKey, d.remoteIP)
		}
		done <- sftpErrorMap(perr)
	}()

	return &sftpFileWriter{
		streamingWriterAt: &streamingWriterAt{w: pw},
		gate:              d.gate(bucket, object, obstor.SFTPActionPutObject),
		pw:                pw,
		done:              done,
		accessKey:         d.accessKey,
		bucket:            bucket,
		object:            object,
	}, nil
}

// quotaReader enforces bucket quota as upload bytes arrive.
type quotaReader struct {
	r       io.Reader
	bucket  string
	total   int64
	checked int64
}

func (q *quotaReader) Read(p []byte) (int, error) {
	n, err := q.r.Read(p)
	q.total += int64(n)
	// Check quota in 32 MiB increments.
	if q.total-q.checked >= 32<<20 {
		q.checked = q.total
		if qerr := obstor.SFTPCheckQuota(q.bucket, q.total); qerr != nil {
			return n, qerr
		}
	}
	return n, err
}

// Filecmd implements sftp.FileCmder.
func (d *sftpDriver) Filecmd(r *xsftp.Request) error {
	ctx := context.Background()

	objAPI, err := d.getObjectLayer()
	if err != nil {
		return err
	}

	switch r.Method {
	case "Setstat":
		return nil // No-op, S3 doesn't support chmod/chown/chtimes.

	case "Rename":
		srcBucket, srcObject := parseSFTPPath(r.Filepath)
		dstBucket, dstObject := parseSFTPPath(r.Target)
		if srcBucket == "" || srcObject == "" || dstBucket == "" || dstObject == "" {
			return os.ErrInvalid
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, srcBucket, srcObject, obstor.SFTPActionGetObject); err != nil {
			return os.ErrPermission
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, dstBucket, dstObject, obstor.SFTPActionPutObject); err != nil {
			return os.ErrPermission
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, srcBucket, srcObject, obstor.SFTPActionDeleteObject); err != nil {
			return os.ErrPermission
		}
		if srcBucket == dstBucket && srcObject == dstObject {
			if _, err := objAPI.GetObjectInfo(ctx, srcBucket, srcObject, obstor.ObjectOptions{}); err != nil {
				return sftpErrorMap(err)
			}
			return nil
		}
		created, removed, err := renameObject(ctx, objAPI, srcBucket, srcObject, dstBucket, dstObject)
		if created.Name != "" {
			sftpNotify(event.ObjectCreatedPut, dstBucket, created, d.accessKey, d.remoteIP)
		}
		if err == nil {
			d.notifyDelete(srcBucket, srcObject, removed)
		}
		return d.record("RenameObject", dstBucket, dstObject, err)

	case "Rmdir":
		bucket, prefix := parseSFTPPath(r.Filepath)
		if bucket == "" {
			return os.ErrPermission
		}
		if prefix == "" {
			// Manage buckets via S3 or the console to refresh caches.
			return os.ErrPermission
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, prefix, obstor.SFTPActionDeleteObject); err != nil {
			return os.ErrPermission
		}
		opts, err := obstor.SFTPObjectOptions(bucket, false)
		if err != nil {
			return os.ErrPermission
		}
		// Delete directory marker if it exists.
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		_, _ = objAPI.DeleteObject(ctx, bucket, prefix, opts)
		return d.record("DeleteObject", bucket, prefix, nil)

	case "Mkdir":
		bucket, prefix := parseSFTPPath(r.Filepath)
		if bucket == "" {
			return os.ErrInvalid
		}
		if prefix == "" {
			// Manage buckets via S3 or the console.
			return os.ErrPermission
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, prefix, obstor.SFTPActionPutObject); err != nil {
			return os.ErrPermission
		}
		opts, err := obstor.SFTPObjectOptions(bucket, true)
		if err != nil {
			return os.ErrPermission
		}
		// Create a directory marker object.
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		hashReader, err := hash.NewReader(bytes.NewReader(nil), 0, "", "", 0)
		if err != nil {
			return d.record("PutObject", bucket, prefix, err)
		}
		_, err = objAPI.PutObject(ctx, bucket, prefix, obstor.NewPutObjReader(hashReader), opts)
		return d.record("PutObject", bucket, prefix, sftpErrorMap(err))

	case "Remove":
		bucket, object := parseSFTPPath(r.Filepath)
		if bucket == "" || object == "" {
			return os.ErrInvalid
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, object, obstor.SFTPActionDeleteObject); err != nil {
			return os.ErrPermission
		}
		opts, err := obstor.SFTPObjectOptions(bucket, false)
		if err != nil {
			return os.ErrPermission
		}
		oi, err := objAPI.DeleteObject(ctx, bucket, object, opts)
		if err == nil {
			d.notifyDelete(bucket, object, oi)
		}
		return d.record("DeleteObject", bucket, object, sftpErrorMap(err))

	case "Symlink":
		return fmt.Errorf("symlinks are not supported")

	case "Link":
		return fmt.Errorf("hard links are not supported")
	}

	return fmt.Errorf("unsupported command: %s", r.Method)
}

// notifyDelete emits a removal or delete marker event.
func (d *sftpDriver) notifyDelete(bucket, object string, oi obstor.ObjectInfo) {
	name := event.ObjectRemovedDelete
	if oi.DeleteMarker {
		name = event.ObjectRemovedDeleteMarkerCreated
	}
	oi.Bucket, oi.Name = bucket, object
	sftpNotify(name, bucket, oi, d.accessKey, d.remoteIP)
}

// Record authorized SFTP mutation
func (d *sftpDriver) record(api, bucket, object string, err error) error {
	status := http.StatusOK
	if err != nil {
		status = http.StatusInternalServerError
	}
	recordActivity("sftp", d.accessKey, api, bucket, object, status)
	return err
}

// renameObject copies then deletes, setting created after copying.
func renameObject(ctx context.Context, objAPI obstor.ObjectLayer, srcBucket, srcObject, dstBucket, dstObject string) (created, removed obstor.ObjectInfo, err error) {
	reader, err := objAPI.GetObjectNInfo(ctx, srcBucket, srcObject, nil, nil, obstor.ReadLock, obstor.ObjectOptions{})
	if err != nil {
		return created, removed, sftpErrorMap(err)
	}
	closeReader := sync.OnceFunc(func() { _ = reader.Close() })
	defer closeReader()
	// Use decoded size because the reader returns original content.
	srcSize, err := reader.ObjInfo.GetActualSize()
	if err != nil {
		return created, removed, sftpErrorMap(err)
	}
	putOpts, err := obstor.SFTPObjectOptions(dstBucket, true)
	if err != nil {
		return created, removed, os.ErrPermission
	}
	delOpts, err := obstor.SFTPObjectOptions(srcBucket, false)
	if err != nil {
		return created, removed, os.ErrPermission
	}
	if srcBucket != dstBucket {
		if err := obstor.SFTPCheckQuota(dstBucket, srcSize); err != nil {
			return created, removed, sftpErrorMap(err)
		}
	}
	putOpts.UserDefined = renameMetadata(reader.ObjInfo)
	hashReader, err := hash.NewReader(reader, srcSize, "", "", srcSize)
	if err != nil {
		return created, removed, err
	}
	created, err = objAPI.PutObject(ctx, dstBucket, dstObject, obstor.NewPutObjReader(hashReader), putOpts)
	if err != nil {
		return obstor.ObjectInfo{}, removed, sftpErrorMap(err)
	}
	closeReader()
	removed, err = objAPI.DeleteObject(ctx, srcBucket, srcObject, delOpts)
	return created, removed, sftpErrorMap(err)
}

// renameMetadata keeps content headers and user metadata.
func renameMetadata(oi obstor.ObjectInfo) map[string]string {
	meta := map[string]string{}
	for k, v := range oi.UserDefined {
		switch lk := strings.ToLower(k); {
		case strings.HasPrefix(lk, "x-amz-meta-"), lk == "content-type", lk == "content-encoding", lk == "content-disposition", lk == "content-language", lk == "cache-control":
			meta[k] = v
		}
	}
	if oi.ContentType != "" {
		meta["content-type"] = oi.ContentType
	}
	return meta
}

// Filelist implements sftp.FileLister.
func (d *sftpDriver) Filelist(r *xsftp.Request) (xsftp.ListerAt, error) {
	ctx := context.Background()

	objAPI, err := d.getObjectLayer()
	if err != nil {
		return nil, err
	}

	bucket, prefix := parseSFTPPath(r.Filepath)

	switch r.Method {
	case "List":
		if bucket == "" {
			// List buckets.
			buckets, err := objAPI.ListBuckets(ctx)
			if err != nil {
				return nil, sftpErrorMap(err)
			}
			entries := make([]os.FileInfo, 0, len(buckets))
			for _, b := range buckets {
				if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, b.Name, "", obstor.SFTPActionListBucket); err != nil {
					continue
				}
				entries = append(entries, &sftpFileInfo{
					name:    b.Name,
					size:    0,
					mode:    os.ModeDir | 0755,
					modTime: b.Created,
					isDir:   true,
				})
			}
			return listerAt(entries), nil
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, "", obstor.SFTPActionListBucket); err != nil {
			return nil, os.ErrPermission
		}

		// List objects in bucket with prefix.
		if prefix != "" && !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		result, err := objAPI.ListObjects(ctx, bucket, prefix, "", "/", 10000)
		if err != nil {
			return nil, sftpErrorMap(err)
		}

		entries := make([]os.FileInfo, 0, len(result.Prefixes)+len(result.Objects))
		// Directories (common prefixes).
		for _, p := range result.Prefixes {
			name := strings.TrimPrefix(p, prefix)
			name = strings.TrimSuffix(name, "/")
			if name == "" {
				continue
			}
			entries = append(entries, &sftpFileInfo{
				name:    name,
				size:    0,
				mode:    os.ModeDir | 0755,
				modTime: time.Time{},
				isDir:   true,
			})
		}
		// Objects.
		for _, obj := range result.Objects {
			name := strings.TrimPrefix(obj.Name, prefix)
			if name == "" || strings.HasSuffix(name, "/") {
				continue // skip directory markers
			}
			entries = append(entries, &sftpFileInfo{
				name:    name,
				size:    actualSize(obj),
				mode:    0644,
				modTime: obj.ModTime,
				isDir:   false,
			})
		}
		return listerAt(entries), nil

	case "Stat":
		if bucket == "" {
			// Stat root.
			return listerAt([]os.FileInfo{&sftpFileInfo{
				name:    "/",
				size:    0,
				mode:    os.ModeDir | 0755,
				modTime: time.Now(),
				isDir:   true,
			}}), nil
		}
		if err := obstor.CheckSFTPAccess(d.accessKey, d.remoteIP, bucket, prefix, obstor.SFTPActionListBucket); err != nil {
			return nil, os.ErrPermission
		}
		if prefix == "" {
			// Stat a bucket.
			bi, err := objAPI.GetBucketInfo(ctx, bucket)
			if err != nil {
				return nil, sftpErrorMap(err)
			}
			return listerAt([]os.FileInfo{&sftpFileInfo{
				name:    bi.Name,
				size:    0,
				mode:    os.ModeDir | 0755,
				modTime: bi.Created,
				isDir:   true,
			}}), nil
		}
		// Stat an object.
		oi, err := objAPI.GetObjectInfo(ctx, bucket, prefix, obstor.ObjectOptions{})
		if err != nil {
			// Maybe it's a directory prefix.
			dirPrefix := prefix
			if !strings.HasSuffix(dirPrefix, "/") {
				dirPrefix += "/"
			}
			result, listErr := objAPI.ListObjects(ctx, bucket, dirPrefix, "", "/", 1)
			if listErr != nil {
				return nil, sftpErrorMap(err)
			}
			if len(result.Objects) > 0 || len(result.Prefixes) > 0 {
				name := strings.TrimSuffix(prefix, "/")
				if idx := strings.LastIndex(name, "/"); idx >= 0 {
					name = name[idx+1:]
				}
				return listerAt([]os.FileInfo{&sftpFileInfo{
					name:    name,
					size:    0,
					mode:    os.ModeDir | 0755,
					modTime: time.Time{},
					isDir:   true,
				}}), nil
			}
			return nil, os.ErrNotExist
		}
		name := oi.Name
		if idx := strings.LastIndex(name, "/"); idx >= 0 {
			name = name[idx+1:]
		}
		return listerAt([]os.FileInfo{&sftpFileInfo{
			name:    name,
			size:    actualSize(oi),
			mode:    0644,
			modTime: oi.ModTime,
			isDir:   false,
		}}), nil

	case "Readlink":
		return nil, fmt.Errorf("readlink is not supported")
	}

	return nil, fmt.Errorf("unsupported list method: %s", r.Method)
}

const sftpWriteReorderMax = 16 << 20

type streamingWriterAt struct {
	mu      sync.Mutex
	w       io.Writer
	off     int64            // next offset the pipe expects
	pending map[int64][]byte // parked out-of-order chunks keyed by offset
	parked  int64            // total bytes currently parked
	err     error            // sticky stream error
}

func (s *streamingWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("invalid negative offset: %d", off)
	}
	if len(p) == 0 {
		// Parking an empty chunk would poison its offset for the real write.
		return 0, nil
	}
	if int64(len(p)) > sftpMaxFileSize-off {
		return 0, fmt.Errorf("file size exceeds maximum allowed (%d bytes)", sftpMaxFileSize)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.err != nil {
		return 0, s.err
	}

	switch {
	case off == s.off:
		n, err := s.w.Write(p)
		s.off += int64(n)
		if err != nil {
			s.err = err
			return n, err
		}
		if err := s.flushParkedLocked(); err != nil {
			return n, err
		}
		return n, nil

	case off > s.off:
		// Concurrent worker is ahead of the stream; park until gap fills.
		if _, dup := s.pending[off]; dup {
			return 0, fmt.Errorf("duplicate SFTP write at offset %d", off)
		}
		if s.parked+int64(len(p)) > sftpWriteReorderMax {
			s.err = fmt.Errorf("out-of-order SFTP write backlog exceeds %d bytes (offset %d, expected %d)", int64(sftpWriteReorderMax), off, s.off)
			return 0, s.err
		}
		buf := make([]byte, len(p))
		copy(buf, p)
		if s.pending == nil {
			s.pending = make(map[int64][]byte)
		}
		s.pending[off] = buf
		s.parked += int64(len(p))
		return len(p), nil

	default: // off < s.off: rewriting already-streamed bytes is impossible
		return 0, fmt.Errorf("non-sequential SFTP write at offset %d (expected %d): streaming uploads cannot rewrite earlier bytes", off, s.off)
	}
}

// flushParkedLocked drains parked chunks that have become sequential.
func (s *streamingWriterAt) flushParkedLocked() error {
	for {
		p, ok := s.pending[s.off]
		if !ok {
			return nil
		}
		delete(s.pending, s.off)
		s.parked -= int64(len(p))
		n, err := s.w.Write(p)
		s.off += int64(n)
		if err != nil {
			s.err = err
			return err
		}
	}
}

type sftpFileWriter struct {
	*streamingWriterAt
	gate      *accessGate
	pw        *io.PipeWriter
	done      chan error
	accessKey string
	bucket    string
	object    string
}

// WriteAt fails when the account loses write access.
func (w *sftpFileWriter) WriteAt(p []byte, off int64) (int, error) {
	if err := w.gate.allowed(); err != nil {
		w.TransferError(err)
		return 0, err
	}
	return w.streamingWriterAt.WriteAt(p, off)
}

func (w *sftpFileWriter) Close() (err error) {
	defer func() {
		status := http.StatusOK
		if err != nil {
			status = http.StatusInternalServerError
		}
		recordActivity("sftp", w.accessKey, "PutObject", w.bucket, w.object, status)
	}()

	w.mu.Lock()
	leftover := w.parked
	streamErr := w.err
	w.mu.Unlock()

	if streamErr != nil {
		_ = w.pw.CloseWithError(streamErr)
		<-w.done
		return streamErr
	}
	if leftover > 0 {
		err := fmt.Errorf("incomplete SFTP upload: %d bytes of out-of-order writes never joined the stream", leftover)
		_ = w.pw.CloseWithError(err)
		<-w.done
		return err
	}

	// Signal EOF to PutObject, then wait for it to finish.
	if err := w.pw.Close(); err != nil {
		return err
	}
	return <-w.done
}

func (w *sftpFileWriter) TransferError(err error) {
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
	_ = w.pw.CloseWithError(err)
}

const (
	sftpReadAheadWindow = 8 << 20
)

var sftpReadSequenceWait = 2 * time.Second

var sftpReadStartWait = 250 * time.Millisecond

type rangeReaderAt struct {
	mu     sync.Mutex
	seq    sync.Cond // lazily bound to mu; signaled whenever curOff changes
	size   int64
	open   func(off int64) (io.ReadCloser, error)
	gate   *accessGate
	cur    io.ReadCloser
	curOff int64
	closed bool
}

func (r *rangeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("invalid negative offset: %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := r.gate.allowed(); err != nil {
		return 0, err
	}

	r.mu.Lock()
	if r.seq.L == nil {
		r.seq.L = &r.mu
	}
	defer r.mu.Unlock()
	defer r.seq.Broadcast()

	if r.closed {
		return 0, os.ErrClosed
	}
	if off >= r.size {
		return 0, io.EOF
	}

	if off > r.curOff && off-r.curOff <= sftpReadAheadWindow {
		wait := sftpReadSequenceWait
		if r.cur == nil && r.curOff == 0 {
			wait = sftpReadStartWait
		}
		expired := false
		t := time.AfterFunc(wait, func() {
			r.mu.Lock()
			expired = true
			r.mu.Unlock()
			r.seq.Broadcast()
		})
		for !expired && !r.closed && off > r.curOff && off-r.curOff <= sftpReadAheadWindow {
			r.seq.Wait()
		}
		t.Stop()
		if r.closed {
			return 0, os.ErrClosed
		}
	}

	if r.cur == nil || off != r.curOff {
		if r.cur != nil {
			_ = r.cur.Close()
			r.cur = nil
		}
		rc, err := r.open(off)
		if err != nil {
			return 0, err
		}
		r.cur = rc
		r.curOff = off
	}

	// Never read past the logical end of the object.
	want := int64(len(p))
	atEnd := false
	if off+want >= r.size {
		want = r.size - off
		atEnd = true
	}

	n, err := io.ReadFull(r.cur, p[:want])
	r.curOff += int64(n)
	if err == io.ErrUnexpectedEOF && atEnd {
		err = io.EOF
	}
	if err == nil && atEnd {
		// Caller asked for more than remained; signal EOF per io.ReaderAt.
		err = io.EOF
	}
	if err != nil && err != io.EOF {
		// Stream is in an unknown state; drop it so the next call re-opens.
		_ = r.cur.Close()
		r.cur = nil
	}
	return n, err
}

func (r *rangeReaderAt) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.seq.L != nil {
		r.seq.Broadcast() // release readers waiting for a predecessor
	}
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}

// Implement sftp.ListerAt
type listerAt []os.FileInfo

func (l listerAt) ListAt(ls []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(ls, l[offset:])
	if n+int(offset) >= len(l) {
		return n, io.EOF
	}
	return n, nil
}

// Implement os.FileInfo
type sftpFileInfo struct {
	name    string
	size    int64
	mode    os.FileMode
	modTime time.Time
	isDir   bool
}

func (fi *sftpFileInfo) Name() string       { return fi.name }
func (fi *sftpFileInfo) Size() int64        { return fi.size }
func (fi *sftpFileInfo) Mode() os.FileMode  { return fi.mode }
func (fi *sftpFileInfo) ModTime() time.Time { return fi.modTime }
func (fi *sftpFileInfo) IsDir() bool        { return fi.isDir }
func (fi *sftpFileInfo) Sys() interface{}   { return nil }

// Map object layer errors to OS-level errors that SFTP clients understand.
func sftpErrorMap(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case obstor.IsErrObjectNotFound(err), obstor.IsErrVersionNotFound(err):
		return os.ErrNotExist
	case obstor.IsErrBucketNotFound(err):
		return os.ErrNotExist
	}
	switch err.(type) {
	case obstor.BucketAlreadyExists, obstor.BucketAlreadyOwnedByYou:
		return os.ErrExist
	case obstor.BucketNotEmpty:
		return fmt.Errorf("directory not empty")
	}
	return err
}
