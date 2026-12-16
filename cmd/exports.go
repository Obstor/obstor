/*
 * MinIO Cloud Storage, (C) 2016-2020 MinIO, Inc.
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

package cmd

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/obstor/obstor/pkg/event"

	"github.com/obstor/obstor/pkg/auth"
	iampolicy "github.com/obstor/obstor/pkg/iam/policy"
	obstorpkg "github.com/obstor/obstor/pkg/obstor"
)

// Exported aliases for sub-packages (cmd/protocols/s3, cmd/protocols/sftp).

type ObjectAPIHandlers = objectAPIHandlers

var (
	NewObjectLayerFn       = newObjectLayerFn
	NewCachedObjectLayerFn = newCachedObjectLayerFn
	CollectAPIStats        = collectAPIStats
	HTTPTraceAll           = httpTraceAll
	HTTPTraceHdrs          = httpTraceHdrs
	MaxClients             = maxClients
	ErrorResponseHandler   = http.HandlerFunc(errorResponseHandler)
	IsErrBucketNotFound    = isErrBucketNotFound
	IsErrObjectNotFound    = isErrObjectNotFound
	IsErrVersionNotFound   = isErrVersionNotFound
	PathJoin               = pathJoin
	MustGetUUID            = mustGetUUID
	IsStringEqual          = isStringEqual
)

const ObstorReservedBucket = obstorpkg.ReservedBucket
const ReadLock = readLock

func MethodNotAllowedHandler(api string) func(w http.ResponseWriter, r *http.Request) {
	return methodNotAllowedHandler(api)
}

func GetActiveCred() auth.Credentials { return globalActiveCred }
func GetIAMSys() *IAMSys              { return globalIAMSys }
func GetCertsDir() *ConfigDir         { return globalCertsDir }
func GetDomainNames() []string        { return globalDomainNames }

// Enforce bucket IAM policy for an SFTP request.
func CheckSFTPAccess(accessKey, remoteIP, bucket, objectName string, action iampolicy.Action) error {
	if bucket != "" && !IsBucketSFTPEnabled(bucket) {
		return fmt.Errorf("SFTP access is disabled for bucket %q", bucket)
	}
	if accessKey == "" {
		return fmt.Errorf("SFTP requires authenticated access")
	}
	// Root user / active cred is always allowed.
	if accessKey == globalActiveCred.AccessKey {
		return nil
	}
	// Include IAM condition keys in SFTP policy checks.
	now := UTCNow()
	conditions := map[string][]string{
		"CurrentTime":     {now.Format(time.RFC3339)},
		"EpochTime":       {strconv.FormatInt(now.Unix(), 10)},
		"SecureTransport": {"true"},
		"SourceIp":        {remoteIP},
		"principaltype":   {"User"},
		"userid":          {accessKey},
		"username":        {accessKey},
	}
	if action == iampolicy.ListBucketAction {
		conditions["prefix"] = []string{objectName}
		conditions["delimiter"] = []string{SlashSeparator}
	}
	// Look up credentials per request to honor account changes.
	cred, ok := globalIAMSys.GetUser(accessKey)
	if !ok || !cred.IsValid() {
		return fmt.Errorf("access denied: account %q is not active", accessKey)
	}
	if !globalIAMSys.IsAllowed(iampolicy.Args{
		AccountName:     accessKey,
		Groups:          cred.Groups,
		Action:          action,
		BucketName:      bucket,
		ObjectName:      objectName,
		ConditionValues: conditions,
		IsOwner:         false,
	}) {
		return fmt.Errorf("access denied: %s on %s/%s", action, bucket, objectName)
	}
	return nil
}

// Apply versioning and checks bucket rules.
func SFTPObjectOptions(bucket string, write bool) (ObjectOptions, error) {
	if rcfg, err := globalBucketObjectLockSys.Get(bucket); err != nil || rcfg.LockEnabled {
		return ObjectOptions{}, fmt.Errorf("bucket %q has object lock enabled and cannot be changed over SFTP", bucket)
	}
	if write {
		if _, err := globalBucketSSEConfigSys.Get(bucket); err == nil || globalAutoEncryption {
			return ObjectOptions{}, fmt.Errorf("bucket %q requires encryption and cannot be written over SFTP", bucket)
		}
	}
	return ObjectOptions{
		Versioned:        globalBucketVersioningSys.Enabled(bucket),
		VersionSuspended: globalBucketVersioningSys.Suspended(bucket),
	}, nil
}

// Emit bucket event for an SFTP object change.
func SFTPNotify(name event.Name, bucket string, oi ObjectInfo, accessKey, remoteIP string) {
	sendEvent(eventArgs{
		EventName:  name,
		BucketName: bucket,
		Object:     oi,
		ReqParams:  map[string]string{"principalId": accessKey, "sourceIPAddress": remoteIP},
		Host:       remoteIP,
		UserAgent:  "SFTP",
	})
}

// Check whether the write fits the bucket's hard quota.
func SFTPCheckQuota(bucket string, size int64) error {
	return enforceBucketQuota(GlobalContext, bucket, size)
}

// Report whether an account or IP hit its failure limit.
func SFTPLoginBlocked(remoteIP, user string) bool {
	return globalWebLoginThrottle.loginBlocked(remoteIP, user)
}

// Record a failed SFTP password attempt.
func SFTPLoginFailed(remoteIP, user string) {
	globalWebLoginThrottle.loginFailed(remoteIP, user)
}

// Aliases IAM action used in SFTP access checks.
type SFTPAction = iampolicy.Action

// IAM action constants exposed for use by the SFTP driver.
var (
	SFTPActionGetObject    iampolicy.Action = iampolicy.GetObjectAction
	SFTPActionPutObject    iampolicy.Action = iampolicy.PutObjectAction
	SFTPActionDeleteObject iampolicy.Action = iampolicy.DeleteObjectAction
	SFTPActionListBucket   iampolicy.Action = iampolicy.ListBucketAction
	SFTPActionGetBucket    iampolicy.Action = iampolicy.GetBucketLocationAction
	SFTPActionCreateBucket iampolicy.Action = iampolicy.CreateBucketAction
	SFTPActionDeleteBucket iampolicy.Action = iampolicy.DeleteBucketAction
	SFTPActionListBuckets  iampolicy.Action = iampolicy.ListAllMyBucketsAction
)
