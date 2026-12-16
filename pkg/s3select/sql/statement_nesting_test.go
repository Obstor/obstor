package sql

import (
	"strings"
	"testing"
	"time"
)

// Reject deep nesting before starting backtracking.
func TestSelectNestingBounded(t *testing.T) {
	start := time.Now()
	if _, err := ParseSelectStatement("select " + strings.Repeat("(", 40)); err == nil {
		t.Fatal("accepted 40 nested parentheses")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("refusal took %v", d)
	}
	if _, err := ParseSelectStatement("select * from S3Object s where ((s.a = '((((((((((') and (s.b > 1))"); err != nil {
		t.Fatal(err)
	}
}
