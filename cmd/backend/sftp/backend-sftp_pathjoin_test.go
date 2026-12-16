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

package sftp

import "testing"

// Path joins keep object names within their bucket.
func TestSFTPPathJoinConfined(t *testing.T) {
	n := &sftpObjects{subPath: "/data"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "/data/"},
		{[]string{"bucket"}, "/data/bucket"},
		{[]string{"bucket", "a/b.txt"}, "/data/bucket/a/b.txt"},
		{[]string{"bucket", "dir/"}, "/data/bucket/dir/"},
		{[]string{"bucket", "../other/secret"}, "/data/bucket/other/secret"},
		{[]string{"bucket", "../../../etc/passwd"}, "/data/bucket/etc/passwd"},
		{[]string{"bucket", "a/../../x"}, "/data/bucket/x"},
		{[]string{"../..", "x"}, "/data/x"},
	} {
		if got := n.sftpPathJoin(tc.args...); got != tc.want {
			t.Errorf("sftpPathJoin(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
