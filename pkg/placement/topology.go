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
	"path"
	"strings"
)

// Topology maps node hosts to regions.
type Topology []regionHosts

type regionHosts struct {
	region string
	globs  []string
}

// ParseTopology parses "region=glob,glob;region=glob".
func ParseTopology(s string) (Topology, error) {
	var t Topology
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		region, hosts, ok := strings.Cut(part, "=")
		region = strings.TrimSpace(region)
		if !ok || region == "" || strings.TrimSpace(hosts) == "" {
			return nil, fmt.Errorf("replication: want region=host,host;region=host, got %q", part)
		}
		rh := regionHosts{region: region}
		for _, g := range strings.Split(hosts, ",") {
			g = strings.TrimSpace(g)
			if _, err := path.Match(g, ""); err != nil || g == "" {
				return nil, fmt.Errorf("replication: bad host pattern %q in region %q", g, region)
			}
			rh.globs = append(rh.globs, g)
		}
		t = append(t, rh)
	}
	return t, nil
}

// RegionOf returns the first region with a glob matching host:port or host.
func (t Topology) RegionOf(hostPort, host string) (string, bool) {
	for _, rh := range t {
		for _, g := range rh.globs {
			if ok, _ := path.Match(g, hostPort); ok {
				return rh.region, true
			}
			if ok, _ := path.Match(g, host); ok {
				return rh.region, true
			}
		}
	}
	return "", false
}
