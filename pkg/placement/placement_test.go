/*
 * PGG Obstor, (C) 2021-2026 PGG, Inc.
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

package placement

import (
	"fmt"
	"reflect"
	"testing"
)

func TestParsePolicy(t *testing.T) {
	for in, want := range map[string]Policy{
		"": {}, "off": {}, "regions:2": {2, 1}, "nodes:3": {1, 3}, " Regions:1 ": {1, 1},
	} {
		got, err := ParsePolicy(in)
		if err != nil || got != want {
			t.Errorf("ParsePolicy(%q) = %v, %v; want %v", in, got, err, want)
		}
		if again, _ := ParsePolicy(got.String()); again != got {
			t.Errorf("%q does not round-trip through %q", in, got.String())
		}
	}
	for _, bad := range []string{"regions", "regions:0", "regions:33", "zones:2", "nodes:x", "2"} {
		if _, err := ParsePolicy(bad); err == nil {
			t.Errorf("ParsePolicy(%q) accepted", bad)
		}
	}
}

func TestWriteQuorum(t *testing.T) {
	for copies, want := range map[int]int{1: 1, 2: 1, 3: 2, 4: 2, 5: 3} {
		if got := WriteQuorum(copies); got != want {
			t.Errorf("WriteQuorum(%d) = %d, want %d", copies, got, want)
		}
	}
}

func TestTopology(t *testing.T) {
	topo, err := ParseTopology("us-east-1=10.0.0.1,use1-*; eu-west-1=127.0.0.1:9003")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ hostPort, host, want string }{
		{"10.0.0.1:9000", "10.0.0.1", "us-east-1"},
		{"use1-3.svc:9000", "use1-3.svc", "us-east-1"},
		{"127.0.0.1:9003", "127.0.0.1", "eu-west-1"},
	} {
		if got, ok := topo.RegionOf(c.hostPort, c.host); !ok || got != c.want {
			t.Errorf("RegionOf(%s) = %q, %v; want %q", c.hostPort, got, ok, c.want)
		}
	}
	if _, ok := topo.RegionOf("127.0.0.1:9001", "127.0.0.1"); ok {
		t.Error("unmapped host matched")
	}
	for _, bad := range []string{"us-east-1", "=a", "r=", "r=[a"} {
		if _, err := ParseTopology(bad); err == nil {
			t.Errorf("ParseTopology(%q) accepted", bad)
		}
	}
}

// layout builds 3 regions with 2 nodes each and 2 disks per node.
func layout() []Disk {
	var disks []Disk
	for _, r := range []string{"a", "b", "c"} {
		for n := 0; n < 2; n++ {
			for d := 0; d < 2; d++ {
				disks = append(disks, Disk{Region: r, Node: fmt.Sprintf("%s%d", r, n)})
			}
		}
	}
	return disks
}

func TestPlace(t *testing.T) {
	disks := layout()
	used := map[int]int{}
	for i := 0; i < 500; i++ {
		key := fmt.Sprintf("bucket/obj-%d", i)

		two := Place(key, disks, Policy{Regions: 2, Nodes: 1})
		if len(two) != 2 || disks[two[0]].Region == disks[two[1]].Region {
			t.Fatalf("regions:2 placed %v", two)
		}
		if !reflect.DeepEqual(two, Place(key, disks, Policy{Regions: 2, Nodes: 1})) {
			t.Fatal("placement not deterministic")
		}
		for _, d := range two {
			used[d]++
		}

		// Adding a region preserves existing copies.
		three := Place(key, disks, Policy{Regions: 3, Nodes: 1})
		if len(three) != 3 || Regions([]Disk{disks[three[0]], disks[three[1]], disks[three[2]]}) != 3 {
			t.Fatalf("regions:3 placed %v", three)
		}
		for _, d := range two {
			if !contains(three, d) {
				t.Fatalf("regions:3 %v dropped a regions:2 copy %v", three, two)
			}
		}

		nodes := Place(key, disks, Policy{Regions: 1, Nodes: 2})
		if len(nodes) != 2 || disks[nodes[0]].Region != disks[nodes[1]].Region || disks[nodes[0]].Node == disks[nodes[1]].Node {
			t.Fatalf("nodes:2 placed %v", nodes)
		}

		// Fall back to extra nodes and cap placement at disk count.
		wide := Place(key, disks, Policy{Regions: 5, Nodes: 1})
		if len(wide) != 5 {
			t.Fatalf("regions:5 on 3 regions placed %v", wide)
		}
		if all := Place(key, disks, Policy{Regions: 32, Nodes: 1}); len(all) != len(disks) {
			t.Fatalf("regions:32 placed %d of %d disks", len(all), len(disks))
		}
	}
	if len(used) != len(disks) {
		t.Errorf("regions:2 used %d of %d disks over 500 keys", len(used), len(disks))
	}
	if got := Place("k", disks, Policy{}); got != nil {
		t.Errorf("off placed %v", got)
	}
}

// Keep both replicas in one region when it has enough nodes.
func TestPlaceNodesPrefersFittingRegion(t *testing.T) {
	disks := []Disk{{"us", "us1"}, {"us", "us1"}, {"us", "us2"}, {"us", "us2"}, {"eu", "eu1"}, {"eu", "eu1"}}
	for i := 0; i < 200; i++ {
		got := Place(fmt.Sprintf("b/o%d", i), disks, Policy{Regions: 1, Nodes: 2})
		if len(got) != 2 || disks[got[0]].Region != "us" || disks[got[1]].Region != "us" || disks[got[0]].Node == disks[got[1]].Node {
			t.Fatalf("nodes:2 placed %v", got)
		}
	}
}

func contains(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
