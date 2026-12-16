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
	"errors"
	"io"
	"net/http"
	"time"
)

// Bound S3 client I/O waits while holding locks or slots.
var (
	// slowClientIdle caps wait time for one client read or write.
	slowClientIdle = 2 * time.Minute
	// slowClientGrace delays rate checks during initial client waits.
	slowClientGrace = time.Minute
	// slowClientMinRate sets upload bytes per second of client wait.
	slowClientMinRate int64 = 1024
)

// slowClientWriteChunk caps writes for the download rate floor.
const slowClientWriteChunk = 256 << 10

var errSlowClient = errors.New("client is sending the request body too slowly")

// slowClientGuard limits waits and clears deadlines on return.
func slowClientGuard(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = &slowClientBody{ReadCloser: r.Body, rc: rc}
		}
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
		f(&slowClientWriter{ResponseWriter: w, rc: rc}, r)
	}
}

type slowClientBody struct {
	io.ReadCloser
	rc     *http.ResponseController
	waited time.Duration
	total  int64
}

func (b *slowClientBody) Read(p []byte) (int, error) {
	start := time.Now()
	_ = b.rc.SetReadDeadline(start.Add(slowClientIdle))
	n, err := b.ReadCloser.Read(p)
	// Clear deadlines so connection-close detection stays pending.
	_ = b.rc.SetReadDeadline(time.Time{})
	b.waited += time.Since(start)
	b.total += int64(n)
	if err == nil && b.waited > slowClientGrace && b.total < int64(b.waited.Seconds())*slowClientMinRate {
		return n, errSlowClient
	}
	return n, err
}

type slowClientWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (w *slowClientWriter) Write(p []byte) (written int, err error) {
	for len(p) > 0 {
		chunk := p[:min(len(p), slowClientWriteChunk)]
		_ = w.rc.SetWriteDeadline(time.Now().Add(slowClientIdle))
		n, err := w.ResponseWriter.Write(chunk)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func (w *slowClientWriter) Flush() {
	_ = w.rc.SetWriteDeadline(time.Now().Add(slowClientIdle))
	_ = w.rc.Flush()
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (w *slowClientWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
