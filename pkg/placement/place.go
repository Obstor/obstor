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
	"crypto/sha256"
	"encoding/binary"
	"sort"
	"strconv"
)

// Disk identifies a drive's region and node.
type Disk struct {
	Region string
	Node   string
}

// Regions counts distinct regions across disks.
func Regions(disks []Disk) int {
	seen := map[string]struct{}{}
	for _, d := range disks {
		seen[d.Region] = struct{}{}
	}
	return len(seen)
}

func score(key, label string) uint64 {
	// TODO: Use seeded xxhash if placement hashing becomes a bottleneck.
	sum := sha256.Sum256([]byte(label + "\x00" + key))
	return binary.BigEndian.Uint64(sum[:8])
}

// Place returns sorted disk indexes for key using rendezvous hashing.
func Place(key string, disks []Disk, p Policy) []int {
	if !p.Enabled() || len(disks) == 0 {
		return nil
	}
	// Keep each node's highest-scoring disk, grouped by region.
	type node struct {
		name  string
		disk  int
		score uint64
	}
	byRegion := map[string]map[string]*node{}
	for i, d := range disks {
		nodes := byRegion[d.Region]
		if nodes == nil {
			nodes = map[string]*node{}
			byRegion[d.Region] = nodes
		}
		s := score(key, "d"+strconv.Itoa(i))
		if n := nodes[d.Node]; n == nil || s > n.score {
			nodes[d.Node] = &node{name: d.Node, disk: i, score: s}
		}
	}
	regions := make([]string, 0, len(byRegion))
	for r := range byRegion {
		regions = append(regions, r)
	}
	sort.Slice(regions, func(i, j int) bool {
		// Prefer regions with enough nodes to keep nodes:N within one region.
		if fi, fj := len(byRegion[regions[i]]) >= p.Nodes, len(byRegion[regions[j]]) >= p.Nodes; fi != fj {
			return fi
		}
		si, sj := score(key, "r"+regions[i]), score(key, "r"+regions[j])
		if si != sj {
			return si > sj
		}
		return regions[i] < regions[j]
	})

	picked := map[int]bool{}
	var spare []int // one disk per unselected node, in region order
	for ri, r := range regions {
		nodes := make([]*node, 0, len(byRegion[r]))
		for _, n := range byRegion[r] {
			nodes = append(nodes, n)
		}
		sort.Slice(nodes, func(i, j int) bool {
			si, sj := score(key, "n"+nodes[i].name), score(key, "n"+nodes[j].name)
			if si != sj {
				return si > sj
			}
			return nodes[i].name < nodes[j].name
		})
		for ni, n := range nodes {
			if ri < p.Regions && ni < p.Nodes {
				picked[n.disk] = true
			} else {
				spare = append(spare, n.disk)
			}
		}
	}
	// Fill remaining copies from unused nodes, then unused disks.
	want := p.Copies()
	if want > len(disks) {
		want = len(disks)
	}
	for _, d := range spare {
		if len(picked) >= want {
			break
		}
		picked[d] = true
	}
	if len(picked) < want {
		rest := make([]int, 0, len(disks))
		for i := range disks {
			if !picked[i] {
				rest = append(rest, i)
			}
		}
		sort.Slice(rest, func(i, j int) bool {
			return score(key, "d"+strconv.Itoa(rest[i])) > score(key, "d"+strconv.Itoa(rest[j]))
		})
		for _, d := range rest[:want-len(picked)] {
			picked[d] = true
		}
	}
	out := make([]int, 0, len(picked))
	for d := range picked {
		out = append(out, d)
	}
	sort.Ints(out)
	return out
}
