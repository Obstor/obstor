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

package sftp

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"

	obstor "github.com/obstor/obstor/cmd"
	"github.com/obstor/obstor/pkg/hash"
	xsftp "github.com/pkg/sftp"
)

// Keep remote paths within the configured SFTP base.
func TestBackendRefusesRemoteSymlinks(t *testing.T) {
	srvConn, cliConn := net.Pipe()
	srv := xsftp.NewRequestServer(srvConn, xsftp.InMemHandler())
	go srv.Serve()
	defer srv.Close()
	clnt, err := xsftp.NewClientPipe(cliConn, cliConn)
	if err != nil {
		t.Fatal(err)
	}
	defer clnt.Close()

	write := func(name, body string) {
		t.Helper()
		f, err := clnt.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte(body))
		f.Close()
	}
	for _, dir := range []string{"/base/bucket/dir", "/base/.obstor.sys/tmp", "/outside"} {
		if err := clnt.MkdirAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	write("/outside/secret", "secret")
	write("/base/bucket/dir/real", "real")
	for link, target := range map[string]string{
		"/base/bucket/linkfile": "/outside/secret",
		"/base/bucket/linkdir":  "/outside",
		"/base/linkbucket":      "/outside",
	} {
		if err := clnt.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	n := &sftpObjects{clnt: clnt, subPath: "/base"}
	ctx := context.Background()
	if _, err := n.GetObjectInfo(ctx, "bucket", "dir/real", obstor.ObjectOptions{}); err != nil {
		t.Fatalf("regular object: %v", err)
	}
	for _, tc := range []struct{ bucket, object string }{
		{"bucket", "linkfile"}, {"bucket", "linkdir/secret"}, {"linkbucket", "secret"},
	} {
		if _, err := n.GetObjectInfo(ctx, tc.bucket, tc.object, obstor.ObjectOptions{}); err == nil {
			t.Errorf("stat %s/%s went through a symlink", tc.bucket, tc.object)
		}
		var buf bytes.Buffer
		if err := n.getObject(ctx, tc.bucket, tc.object, 0, -1, &buf, "", obstor.ObjectOptions{}); err == nil || buf.Len() > 0 {
			t.Errorf("read %s/%s went through a symlink: %q", tc.bucket, tc.object, buf.String())
		}
		hr, _ := hash.NewReader(bytes.NewReader([]byte("x")), 1, "", "", 1)
		if _, err := n.PutObject(ctx, tc.bucket, tc.object, obstor.NewPutObjReader(hr), obstor.ObjectOptions{}); err == nil {
			t.Errorf("write %s/%s went through a symlink", tc.bucket, tc.object)
		}
		if _, err := n.DeleteObject(ctx, tc.bucket, tc.object, obstor.ObjectOptions{}); err == nil {
			t.Errorf("delete %s/%s went through a symlink", tc.bucket, tc.object)
		}
	}
	f, err := clnt.Open("/outside/secret")
	if err != nil {
		t.Fatalf("file outside the base path was removed: %v", err)
	}
	body, _ := io.ReadAll(f)
	if string(body) != "secret" {
		t.Fatalf("file outside the base path changed: %q", body)
	}
	if _, entries, _ := n.listDirFactory()("bucket", "linkdir/", ""); len(entries) != 0 {
		t.Errorf("listing went through a symlink: %v", entries)
	}
	_, entries, _ := n.listDirFactory()("bucket", "", "")
	for _, e := range entries {
		if e == "linkfile" || e == "linkdir/" || e == "linkdir" {
			t.Errorf("listing shows symlink %q", e)
		}
	}
}
