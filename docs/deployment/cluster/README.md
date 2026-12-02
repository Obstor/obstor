# Obstor Cluster Deployment and Replication

This guide covers running one Obstor cluster across several nodes and regions, and choosing how many copies of each object it keeps.

## How data is stored

A cluster groups its drives into erasure sets of 4 to 16 drives. What happens inside a set depends on the replication policy of the bucket:

| Policy | What is stored | Survives |
|---|---|---|
| `off` (default) | The object is erasure coded across every drive of its set. | Loss of up to half the drives of the set. |
| `regions:N` | N full copies, each in a different region. Which node inside a region holds the copy does not matter. | Loss of N-1 of those regions. |
| `nodes:N` | N full copies on N different nodes, all in one region. | Loss of N-1 of those nodes. |

Placement is computed from the object name, so every node agrees on where an object lives without a lookup table. Growing `regions:2` to `regions:3` keeps the two existing copies where they are and adds a third.

## Configuration

Set these on **every** node. Nodes refuse to join a cluster whose values differ from their own.

| Variable | Default | Meaning |
|---|---|---|
| `OBSTOR_REPLICATION` | `off` | Cluster default policy: `off`, `regions:N` or `nodes:N`, N from 1 to 32. |
| `OBSTOR_REGIONS` | empty | Which nodes are in which region: `region=host,host;region=host`. Host patterns accept `*` and `?`, and match the endpoint host name, or `host:port` if you include a port. |

With `OBSTOR_REGIONS` empty the whole cluster is one region. When it is set, every node must match a pattern or the server refuses to start.

A bucket can override the cluster default in the console under Bucket settings | Replication. A CDN bucket can run `regions:10` while a logs bucket in the same cluster runs `regions:1`. Changing a bucket policy, or restarting the cluster with a new `OBSTOR_REPLICATION`, moves the affected objects in the background; objects stay readable while they move. `nodes:N` picks a region that has at least N nodes.

## Deploying a 3-node, 2-region cluster

Two nodes in `us-east-1`, one in `eu-west-1`, two drives each, one copy of every object in each region:

```sh
export OBSTOR_ROOT_USER=admin
export OBSTOR_ROOT_PASSWORD=change-this-secret
export OBSTOR_REPLICATION=regions:2
export OBSTOR_REGIONS="us-east-1=use1-a.example.net,use1-b.example.net;eu-west-1=euw1-a.example.net"

obstor server \
  http://use1-a.example.net/mnt/data{1...2} \
  http://use1-b.example.net/mnt/data{1...2} \
  http://euw1-a.example.net/mnt/data{1...2}
```

Run the same command with the same environment on all three nodes. Every node must reach every other node on the server port, and clocks must be synchronized.

Every erasure set should contain drives from each region you want copies in. List the same number of drives per node and the same number of nodes per region and this holds. If a set spans fewer regions than the policy asks for, the server logs a warning at startup and puts the extra copies on other nodes of the regions it has.

## Kubernetes

A replicated deployment is **one** Obstor cluster stretched over your regions, not one cluster per region. Each pod needs a DNS name that every other pod can resolve and reach, across clusters. Multi-cluster services (MCS API, Submariner, Cilium Cluster Mesh, or a service mesh with a flat network) all provide this.

Give every pod the same environment. With one StatefulSet per region, named after the region, a glob per region is enough:

```yaml
env:
  - name: OBSTOR_REPLICATION
    value: "regions:2"
  - name: OBSTOR_REGIONS
    value: "us-east-1=obstor-use1-*;eu-west-1=obstor-euw1-*;ap-south-1=obstor-aps1-*"
args:
  - server
  - http://obstor-use1-{0...3}.obstor.use1.svc.clusterset.local/data{1...2}
  - http://obstor-euw1-{0...3}.obstor.euw1.svc.clusterset.local/data{1...2}
  - http://obstor-aps1-{0...3}.obstor.aps1.svc.clusterset.local/data{1...2}
```

With the operator, set the same two variables in the tenant `env` list and create one pool per region.

Point each point of presence at the pods of its own region. Any node serves any object: it reads its own copy when it has one, and otherwise reads from a node that does.

## Availability

- A write succeeds when half of the copies, rounded up, are on disk: 1 of 2, 2 of 3, 2 of 4. Copies that were unreachable are written when their node returns.
- A read needs one copy.
- Independently of copies, every request takes a cluster lock. Reads need half of the nodes reachable, writes need more than half. A cluster with two equal regions therefore stays readable but turns read-only while one region is down. Run three or more regions, with `regions:2` if two copies are enough, to keep accepting writes through a region outage.
- Bucket settings, users and policies are always erasure coded across the full set, whatever the bucket policy says.

## Recovery

A node started with a different `OBSTOR_REPLICATION` or `OBSTOR_REGIONS` than its peers never initializes its storage: it logs `incorrect configuration` and forwards S3 requests to a healthy peer until the setting is fixed.

A copy that fails its checksum on read is skipped, the request is served from another copy, and the bad copy is rewritten. Copies that are never read are checked only when bitrot scanning is enabled (`heal bitrotscan=on`).

A node that comes back, or a replaced drive, is filled by the same healing process that erasure-coded data uses: the scanner and the heal queue find objects with a missing copy and write it. No manual step is needed.

## Limits

- Changing a bucket from a replicated policy to `off` leaves existing objects as full copies. They stay readable. Upload them again to erasure code them.
- An object deleted while one of its copies is unreachable is finished when that node returns. If every node holding the delete record goes down before then, the object is visible again until they are back.
- While objects of a versioned bucket are moving after a policy change, a version listing can be incomplete. Every version stays readable by id.
