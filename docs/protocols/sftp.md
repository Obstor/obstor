# SFTP Protocol

Obstor includes a built-in SFTP server. Any standard SFTP client can read and write objects in buckets that have SFTP access turned on.

## Features

- **Native SFTP protocol support**: no external SFTP server required
- **S3-compatible backend**: files uploaded via SFTP are stored as S3 objects
- **Standard authentication**: uses Obstor IAM credentials for SFTP access
- **Bucket mapping**: each top-level directory is a bucket
- **Per-bucket switch**: a bucket is reachable over SFTP only after SFTP access is turned on for it in the console

## Quick Start

### 1. Enable SFTP

Start Obstor with the SFTP flag enabled:

```bash
export OBSTOR_ROOT_USER=admin
export OBSTOR_ROOT_PASSWORD=choose-a-long-password
obstor server /data --sftp-address :9002
```

The SFTP server will listen on port `9002` by default.

### 2. Connect with an SFTP Client

Use any standard SFTP client to connect:

```bash
sftp -P 9002 admin@localhost
```

The password is the secret key of the account. Create the bucket through the S3 API or the console first, then turn on SFTP access in the bucket's settings.

### 3. Transfer Files

Once connected, standard SFTP commands work as expected:

```bash
sftp> ls
sftp> put myfile.txt mybucket/myfile.txt
sftp> get mybucket/myfile.txt localfile.txt
sftp> mkdir mybucket/reports
sftp> rm mybucket/myfile.txt
```

## Configuration

### SFTP Port

Configure the SFTP listening address:

```bash
obstor server /data --sftp-address :2222
```

### SSH Host Keys

Obstor generates an ed25519 host key on first startup and reuses it afterwards. A host key file that exists but cannot be parsed stops the SFTP server instead of being replaced. To use your own host key:

```bash
obstor server /data --sftp-address :9002 --sftp-ssh-key /path/to/ssh_host_ed25519_key
```

### TLS with SFTP

SFTP uses SSH protocol encryption by default. For additional TLS encryption on the S3 API:

```bash
obstor server /data \
  --sftp-address :9002 \
  --certs-dir /path/to/certs
```

## Access Control

SFTP access uses the same IAM system as the S3 API:

- **Root credentials**: full access to all buckets
- **IAM users**: access controlled by IAM policies
- **Service accounts**: programmatic SFTP access for automation

### Creating an SFTP User

Create the user and attach a policy using Obstor's API or the dashboard. This adds an IAM user with SFTP-capable credentials and binds an access policy (for example `readwrite`) to that user.

The user can then connect via SFTP:

```bash
sftp -P 9002 sftpuser@your-server
```

## Client Compatibility

The SFTP server works with all standard SFTP clients:

| Client | Platform | Status |
|--------|----------|--------|
| OpenSSH sftp | Linux, macOS | Supported |
| WinSCP | Windows | Supported |
| FileZilla | Cross-platform | Supported |
| Cyberduck | macOS, Windows | Supported |
| rclone | Cross-platform | Supported |
| Paramiko (Python) | Cross-platform | Supported |

## Behavior and Limits

- Buckets cannot be created or removed over SFTP. Use the S3 API or the console.
- Uploads replace the whole object. Append and resume of a partial upload are refused.
- Versioned buckets keep a new version per upload, and `rm` writes a delete marker, the same as over S3.
- Buckets with object lock cannot be changed over SFTP. Buckets that require encryption cannot be written over SFTP.
- Hard bucket quotas apply. An upload is checked against the quota every 32 MiB.
- Policy conditions such as `aws:SourceIp` apply to SFTP sessions.
- Bucket notifications fire for uploads, downloads, renames and deletes.
- Access is checked again every 30 seconds during a transfer. A disabled or deleted account loses its open transfers.
- Rename copies the object and deletes the source. User metadata and content type are kept; tags are not.
- Symbolic and hard links are not supported. `chmod`, `chown` and `touch` succeed without effect.
- Failed logins are rate limited per account and per client address: 5 attempts, then one per second.
- One client address may hold 16 connections. One session may hold 32 uploads open.

## Explore Further

- [Obstor Distributed Mode](/docs/distributed) - deploy across multiple nodes
- [TLS Configuration](/docs/tls) - secure your deployment
- [IAM & Policies](/docs/multi-user) - manage user access
- [S3 Backend](/docs/backend/s3) - S3 API compatibility details
