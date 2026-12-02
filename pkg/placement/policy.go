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

// Package placement selects disks for object replicas.
package placement

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// EnvReplication sets the default policy (off, regions:N, or nodes:N).
	EnvReplication = "OBSTOR_REPLICATION"
	// EnvRegions maps nodes to regions using host globs.
	EnvRegions = "OBSTOR_REGIONS"

	// MaxCopies limits replicas per object.
	MaxCopies = 32
)

// Policy sets region and node counts for replicas. Its zero value is off.
type Policy struct {
	Regions int // replica regions
	Nodes   int // replica nodes per region
}

// ParsePolicy parses "off", "regions:N", or "nodes:N".
func ParsePolicy(s string) (Policy, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "off" {
		return Policy{}, nil
	}
	kind, num, ok := strings.Cut(s, ":")
	n, err := strconv.Atoi(num)
	if !ok || err != nil || n < 1 || n > MaxCopies {
		return Policy{}, fmt.Errorf("replication: want off, regions:N or nodes:N with N in 1..%d, got %q", MaxCopies, s)
	}
	switch kind {
	case "regions":
		return Policy{Regions: n, Nodes: 1}, nil
	case "nodes":
		return Policy{Regions: 1, Nodes: n}, nil
	}
	return Policy{}, fmt.Errorf("replication: want off, regions:N or nodes:N, got %q", s)
}

// Enabled reports whether the policy uses replication.
func (p Policy) Enabled() bool { return p.Regions > 0 }

// Copies returns the target replica count per object.
func (p Policy) Copies() int { return p.Regions * p.Nodes }

func (p Policy) String() string {
	switch {
	case !p.Enabled():
		return "off"
	case p.Nodes > 1:
		return "nodes:" + strconv.Itoa(p.Nodes)
	}
	return "regions:" + strconv.Itoa(p.Regions)
}

// WriteQuorum returns half the replica count rounded up, with a minimum of one.
func WriteQuorum(copies int) int {
	if copies <= 1 {
		return 1
	}
	return (copies + 1) / 2
}
