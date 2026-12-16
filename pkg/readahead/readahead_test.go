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

package readahead

import (
	"bytes"
	"crypto/rand"
	"io"
	"testing"
	"time"
)

// Verify long streams with fast and slow consumers.
func TestReaderKeepsDataIntact(t *testing.T) {
	input := make([]byte, 3<<20+123)
	if _, err := rand.Read(input); err != nil {
		t.Fatal(err)
	}
	for _, slow := range []bool{false, true} {
		r, err := NewReaderSize(bytes.NewReader(input), 4, 16<<10)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		p := make([]byte, 7001)
		for i := 0; ; i++ {
			n, err := r.Read(p)
			out.Write(p[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if slow && i%40 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
		_ = r.Close()
		if !bytes.Equal(out.Bytes(), input) {
			t.Fatalf("slow=%v: output differs from input (%d vs %d bytes)", slow, out.Len(), len(input))
		}
	}
}
