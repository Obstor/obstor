package sftp

import (
	"path"
	"strings"
	"testing"
)

// Keep parsed bucket names free of separators and dot segments.
func FuzzSFTPPath(f *testing.F) {
	for _, s := range []string{"/", "/bucket", "/bucket/key", "/bucket/a/b/", "/../etc/passwd", "bucket//key", "/bucket/..", "/./b/./k", "\\bucket\\key"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		clean := path.Clean("/" + p)
		bucket, object := parseSFTPPath(clean)
		if strings.Contains(bucket, "/") || bucket == ".." || bucket == "." {
			t.Fatalf("path %q gave bucket %q", clean, bucket)
		}
		for _, seg := range strings.Split(object, "/") {
			if seg == ".." || seg == "." {
				t.Fatalf("path %q gave object %q with a dot segment", clean, object)
			}
		}
		if clean != "/" && path.Join("/", bucket, object) != clean {
			t.Fatalf("path %q split into %q and %q", clean, bucket, object)
		}
		// Handle unclean paths without panicking.
		parseSFTPPath(p)
	})
}
