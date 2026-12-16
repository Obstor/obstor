package versioning

import (
	"strings"
	"testing"
)

// Reject versioning configurations that specify exclusions.
func TestParseConfigRefusesExclusions(t *testing.T) {
	for _, body := range []string{
		`<VersioningConfiguration><Status>Enabled</Status><ExcludeFolders>true</ExcludeFolders></VersioningConfiguration>`,
		`<VersioningConfiguration><Status>Enabled</Status><ExcludedPrefixes><Prefix>tmp/</Prefix></ExcludedPrefixes></VersioningConfiguration>`,
	} {
		if _, err := ParseConfig(strings.NewReader(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
	if _, err := ParseConfig(strings.NewReader(`<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)); err != nil {
		t.Fatal(err)
	}
}
