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

package jstream

import (
	"strings"
	"testing"
)

// Reject nesting beyond the encoding/json depth limit.
func TestDecoderNestingLimit(t *testing.T) {
	for _, depth := range []int{0, 1} {
		for _, open := range []string{"[", `{"a":`} {
			d := NewDecoder(strings.NewReader(strings.Repeat(open, 5000000)), depth)
			for range d.Stream() {
			}
			if d.Err() == nil {
				t.Errorf("depth %d, %q: expected a nesting error, got %v", depth, open, d.Err())
			}
		}
	}
	d := NewDecoder(strings.NewReader(strings.Repeat("[", 100)+strings.Repeat("]", 100)), 0)
	n := 0
	for range d.Stream() {
		n++
	}
	if n != 1 || d.Err() != nil {
		t.Errorf("ordinary nesting: got %d values, err %v", n, d.Err())
	}
}
