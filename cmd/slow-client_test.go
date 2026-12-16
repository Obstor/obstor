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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Time out stalled or slow clients and keep normal connections usable.
func TestSlowClientGuard(t *testing.T) {
	oldIdle, oldGrace, oldRate := slowClientIdle, slowClientGrace, slowClientMinRate
	defer func() { slowClientIdle, slowClientGrace, slowClientMinRate = oldIdle, oldGrace, oldRate }()
	slowClientIdle, slowClientGrace, slowClientMinRate = 300*time.Millisecond, 400*time.Millisecond, 1<<20

	result := make(chan error, 1)
	big := bytes.Repeat([]byte("x"), 64<<20)
	// Use S3 router wrappers to verify deadlines reach the connection.
	srv := httptest.NewServer(collectAPIStats("test", maxClients(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload":
			_, err := io.Copy(io.Discard, r.Body)
			result <- err
		case "/download":
			_, err := w.Write(big)
			result <- err
		case "/slow-handler":
			io.Copy(io.Discard, r.Body)
			select {
			case <-time.After(3 * slowClientIdle):
				w.Write([]byte("done"))
			case <-r.Context().Done():
				http.Error(w, "canceled", http.StatusServiceUnavailable)
			}
		}
	})))
	defer srv.Close()
	addr := srv.Listener.Addr().String()

	wait := func(name string) error {
		t.Helper()
		select {
		case err := <-result:
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: handler still blocked on the client", name)
			return nil
		}
	}

	// Stall after sending part of the upload.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\npartial")
	if err := wait("stalled upload"); err == nil {
		t.Fatal("stalled upload was not cut off")
	}
	conn.Close()

	// Upload steadily below the minimum rate.
	conn, err = net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT /upload HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\n\r\n")
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				conn.Write([]byte("x"))
			}
		}
	}()
	if err := wait("trickled upload"); err != errSlowClient {
		t.Fatalf("trickled upload ended with %v, want errSlowClient", err)
	}
	close(stop)
	conn.Close()

	// Leave the download unread.
	conn, err = net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /download HTTP/1.1\r\nHost: x\r\n\r\n")
	if err := wait("unread download"); err == nil {
		t.Fatal("unread download was not cut off")
	}
	conn.Close()

	// Allow slow handlers and reuse the connection.
	client := srv.Client()
	resp, err := client.Post(srv.URL+"/upload", "application/octet-stream", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := wait("normal upload"); err != nil {
		t.Fatalf("normal upload failed: %v", err)
	}
	resp, err = client.Get(srv.URL + "/download")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err := wait("normal download"); err != nil || n != int64(len(big)) {
		t.Fatalf("normal download: %d bytes, %v", n, err)
	}
	for i := 0; i < 2; i++ {
		resp, err = client.Post(srv.URL+"/slow-handler", "text/plain", strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "done" {
			t.Fatalf("slow handler round %d answered %q", i, body)
		}
		time.Sleep(2 * slowClientIdle)
	}
}
