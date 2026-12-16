package policy

import (
	"strings"
	"testing"
)

// Apply grants and denies with "s3:*" and reject other patterns.
func TestAllActionsWildcard(t *testing.T) {
	const doc = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["*"]},"Action":["s3:*"],"Resource":["arn:aws:s3:::b","arn:aws:s3:::b/*"]}]}`
	p, err := ParseConfig(strings.NewReader(doc), "b")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []Action{GetObjectAction, PutObjectAction, ListBucketAction, DeleteBucketAction} {
		if !p.Statements[0].Actions.Contains(a) {
			t.Errorf("s3:* does not cover %s", a)
		}
	}
	if p.IsAllowed(Args{AccountName: "u", Action: GetObjectAction, BucketName: "b", ObjectName: "k", IsOwner: false}) {
		t.Error("Deny s3:* allowed GetObject")
	}
	for _, bad := range []string{"s3:Get*", "*", "s3:*Object"} {
		if _, err := ParseConfig(strings.NewReader(strings.Replace(doc, "s3:*", bad, 1)), "b"); err == nil {
			t.Errorf("accepted action %q", bad)
		}
	}
}
