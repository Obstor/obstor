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

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	jwtgo "github.com/golang-jwt/jwt/v4"
	xjwt "github.com/obstor/obstor/cmd/jwt"
	"github.com/obstor/obstor/pkg/auth"
	iampolicy "github.com/obstor/obstor/pkg/iam/policy"
	"github.com/obstor/obstor/pkg/madmin"
)

// Confine bulk deletes to the requested bucket.
func TestDeleteObjectsNoTraversal(t *testing.T) {
	ExecObjectLayerTest(t, func(obj ObjectLayer, instanceType string, t TestErrHandler) {
		ctx := context.Background()
		for _, b := range []string{"attacker", "victim"} {
			if err := obj.MakeBucketWithLocation(ctx, b, BucketOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		data := []byte("keep me")
		if _, err := obj.PutObject(ctx, "victim", "obj", mustGetPutObjReader(t, bytes.NewReader(data), int64(len(data)), "", ""), ObjectOptions{}); err != nil {
			t.Fatal(err)
		}
		_, errs := obj.DeleteObjects(ctx, "attacker", []ObjectToDelete{{ObjectName: "../victim/obj"}, {ObjectName: "x/../../victim/obj"}}, ObjectOptions{})
		for i, err := range errs {
			if err == nil {
				t.Errorf("%s: key %d with '..' was accepted", instanceType, i)
			}
		}
		if _, err := obj.GetObjectInfo(ctx, "victim", "obj", ObjectOptions{}); err != nil {
			t.Fatalf("%s: object in other bucket was deleted: %v", instanceType, err)
		}
	})
}

// Give server-derived policy conditions precedence over client values.
func TestConditionValuesNotSpoofable(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9000/bucket/object?SourceIp=9.9.9.9&username=admin&prefix=a/", nil)
	r.RemoteAddr = "192.0.2.7:1234"
	r.Header.Set("Sourceip", "10.0.0.1")
	r.Header.Set("Username", "admin")
	r.Header.Set("Securetransport", "true")
	r.Header.Set("X-Amz-Acl", "private")
	vals := getConditionValues(r, "", "alice", map[string]interface{}{"userid": "admin", "groups": "dev"})

	for key, want := range map[string]string{"SourceIp": "192.0.2.7", "username": "alice", "userid": "alice", "SecureTransport": "false"} {
		for k, v := range vals {
			if strings.EqualFold(k, key) && (len(v) != 1 || v[0] != want) {
				t.Errorf("condition key %q (as %q) = %v, want only %q", key, k, v, want)
			}
		}
	}
	if len(vals["prefix"]) != 1 || vals["X-Amz-Acl"][0] != "private" || vals["groups"][0] != "dev" {
		t.Errorf("ordinary request values were dropped: %v", vals)
	}
}

// Block metadata, unspecified, and multicast update targets.
func TestUpdateDialControl(t *testing.T) {
	for addr, allowed := range map[string]bool{
		"169.254.169.254:80": false,
		"[fe80::1]:80":       false,
		"0.0.0.0:80":         false,
		"[::]:80":            false,
		"224.0.0.1:80":       false,
		"203.0.113.10:443":   true,
		"10.0.0.5:443":       true,
	} {
		if err := updateDialControl("tcp", addr, nil); (err == nil) != allowed {
			t.Errorf("%s: allowed=%v, got err=%v", addr, allowed, err)
		}
	}
}

// Require authentication for bootstrap topology checks.
func TestBootstrapVerifyRequiresAuth(t *testing.T) {
	rec := httptest.NewRecorder()
	(&bootstrapRESTServer{}).VerifyHandler(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9000/obstor/bootstrap/v1/verify", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
}

// Persist random, owner-only root credentials across restarts.
func TestLoadOrCreateRootCredentials(t *testing.T) {
	dir := t.TempDir()
	first, path, err := loadOrCreateRootCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.SecretKey == auth.DefaultAccessKey || len(first.SecretKey) < 32 {
		t.Fatalf("password is not random: %q", first.SecretKey)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("credentials file mode: %v %v", st, err)
	}
	again, _, err := loadOrCreateRootCredentials(dir)
	if err != nil || !again.Equal(first) {
		t.Fatalf("credentials changed across restart: %v", err)
	}
	other, _, _ := loadOrCreateRootCredentials(t.TempDir())
	if other.SecretKey == first.SecretKey {
		t.Fatal("two installs got the same password")
	}
}

// Reject creation if an identity already holds the key.
func TestIAMNoIdentityOverwrite(t *testing.T) {
	obj, fsDir, err := prepareFS()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(fsDir)
	if err = newTestConfig(globalObstorDefaultRegion, obj); err != nil {
		t.Fatal(err)
	}
	newAllSubsystems()
	globalIAMSys.InitStore(obj)
	globalIAMSys.store.loadAll(context.Background(), globalIAMSys)

	for _, u := range []string{"alice-user", "victim-user"} {
		if err := globalIAMSys.CreateUser(u, madmin.UserInfo{SecretKey: "secret12345", Status: madmin.AccountEnabled}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := globalIAMSys.NewServiceAccount(context.Background(), "alice-user", nil, newServiceAccountOpts{accessKey: "victim-user", secretKey: "attacker12345"}); err == nil {
		t.Fatal("service account replaced an existing user")
	}
	sa, err := globalIAMSys.NewServiceAccount(context.Background(), "alice-user", nil, newServiceAccountOpts{accessKey: "alice-svc-1", secretKey: "svcsecret12345"})
	if err != nil {
		t.Fatal(err)
	}
	if err := globalIAMSys.CreateUser(sa.AccessKey, madmin.UserInfo{SecretKey: "secret12345", Status: madmin.AccountEnabled}); err == nil {
		t.Fatal("service account was rewritten as a regular user")
	}
}

// Use server-issued claims for console authorization.
func TestWebClaimsNotForgeable(t *testing.T) {
	obj, fsDir, err := prepareFS()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(fsDir)
	if err = newTestConfig(globalObstorDefaultRegion, obj); err != nil {
		t.Fatal(err)
	}
	newAllSubsystems()
	globalIAMSys.InitStore(obj)
	globalIAMSys.store.loadAll(context.Background(), globalIAMSys)

	if err := globalIAMSys.CreateUser("parent-user", madmin.UserInfo{SecretKey: "secret12345", Status: madmin.AccountEnabled}); err != nil {
		t.Fatal(err)
	}
	restricted, err := iampolicy.ParseConfig(strings.NewReader(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::one/*"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sa, err := globalIAMSys.NewServiceAccount(context.Background(), "parent-user", nil, newServiceAccountOpts{sessionPolicy: restricted})
	if err != nil {
		t.Fatal(err)
	}

	forged := xjwt.NewMapClaims()
	forged.SetExpiry(UTCNow().Add(time.Minute))
	forged.SetAccessKey(sa.AccessKey)
	forged.MapClaims[parentClaim] = "parent-user"
	forged.MapClaims[iamPolicyClaimNameSA()] = "inherited-policy"
	token, err := jwtgo.NewWithClaims(jwtgo.SigningMethodHS512, forged).SignedString([]byte(sa.SecretKey))
	if err != nil {
		t.Fatal(err)
	}
	claims, _, err := webTokenAuthenticate(token)
	if err != nil {
		t.Fatal(err)
	}
	if got := claims.MapClaims[iamPolicyClaimNameSA()]; got != "embedded-policy" {
		t.Fatalf("forged policy claim was trusted: %v", got)
	}

	for name, want := range map[string]bool{"alice": true, "../users/alice": false, "a/b": false, `a\b`: false, "..": false, "": false} {
		if auth.IsNameSafe(name) != want {
			t.Errorf("IsNameSafe(%q) != %v", name, want)
		}
	}
}

// Check held policies for admins without policy creation rights.
func TestCanGrantPolicies(t *testing.T) {
	obj, fsDir, err := prepareFS()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(fsDir)
	if err = newTestConfig(globalObstorDefaultRegion, obj); err != nil {
		t.Fatal(err)
	}
	newAllSubsystems()
	globalIAMSys.InitStore(obj)
	globalIAMSys.store.loadAll(context.Background(), globalIAMSys)

	for name, doc := range map[string]string{
		"attach-only": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["admin:AttachUserOrGroupPolicy"]}]}`,
		"author":      `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["admin:AttachUserOrGroupPolicy","admin:CreatePolicy"]}]}`,
		"everything":  `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["admin:*"]},{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::*"]}]}`,
	} {
		p, err := iampolicy.ParseConfig(strings.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		if err = globalIAMSys.SetPolicy(name, *p); err != nil {
			t.Fatal(err)
		}
	}
	for user, pol := range map[string]string{"delegate-user": "attach-only", "author-user": "author"} {
		if err := globalIAMSys.CreateUser(user, madmin.UserInfo{SecretKey: "secret12345", Status: madmin.AccountEnabled}); err != nil {
			t.Fatal(err)
		}
		if err := globalIAMSys.PolicyDBSet(user, pol, false); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		user     string
		owner    bool
		policies []string
		want     bool
	}{
		{"delegate-user", false, []string{"everything"}, false},
		{"delegate-user", false, []string{"attach-only", "everything"}, false},
		{"delegate-user", false, []string{"attach-only"}, true},
		{"author-user", false, []string{"everything"}, true},
		{globalActiveCred.AccessKey, true, []string{"everything"}, true},
	} {
		got := globalIAMSys.canGrantPolicies(iampolicy.Args{AccountName: tc.user, IsOwner: tc.owner}, tc.policies)
		if got != tc.want {
			t.Errorf("%s granting %v: got %v, want %v", tc.user, tc.policies, got, tc.want)
		}
	}
}

// Apply parent policy changes to active AssumeRole credentials.
func TestSTSFollowsParentPolicy(t *testing.T) {
	obj, fsDir, err := prepareFS()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(fsDir)
	if err = newTestConfig(globalObstorDefaultRegion, obj); err != nil {
		t.Fatal(err)
	}
	newAllSubsystems()
	globalIAMSys.InitStore(obj)
	globalIAMSys.store.loadAll(context.Background(), globalIAMSys)

	for name, action := range map[string]string{"writer": "s3:PutObject", "reader": "s3:GetObject"} {
		p, err := iampolicy.ParseConfig(strings.NewReader(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["` + action + `"],"Resource":["arn:aws:s3:::b/*"]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if err = globalIAMSys.SetPolicy(name, *p); err != nil {
			t.Fatal(err)
		}
	}
	if err := globalIAMSys.CreateUser("sts-parent", madmin.UserInfo{SecretKey: "secret12345", Status: madmin.AccountEnabled}); err != nil {
		t.Fatal(err)
	}
	if err := globalIAMSys.PolicyDBSet("sts-parent", "writer", false); err != nil {
		t.Fatal(err)
	}
	claims := map[string]interface{}{expClaim: UTCNow().Add(time.Hour).Unix(), iamPolicyClaimNameOpenID(): "writer"}
	temp, err := auth.GetNewCredentialsWithMetadata(claims, globalActiveCred.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	temp.ParentUser = "sts-parent"
	if err := globalIAMSys.SetTempUser(temp.AccessKey, temp, "writer"); err != nil {
		t.Fatal(err)
	}

	args := iampolicy.Args{AccountName: temp.AccessKey, Action: iampolicy.PutObjectAction, BucketName: "b", ObjectName: "o", Claims: claims}
	if !globalIAMSys.IsAllowedSTS(args, "sts-parent") {
		t.Fatal("temporary credentials should be allowed while the policy is attached")
	}
	if err := globalIAMSys.PolicyDBSet("sts-parent", "reader", false); err != nil {
		t.Fatal(err)
	}
	if globalIAMSys.IsAllowedSTS(args, "sts-parent") {
		t.Fatal("temporary credentials kept a detached policy")
	}
}

// Count local console failures only against account limits.
func TestLoginThrottle(t *testing.T) {
	th := newLDAPSTSThrottle()
	if th.loginBlocked("203.0.113.9", "alice") {
		t.Fatal("blocked before any failure")
	}
	for i := 0; i < ldapThrottleBurst; i++ {
		th.loginFailed("203.0.113.9", "alice")
	}
	if !th.loginBlocked("203.0.113.9", "alice") || !th.loginBlocked("198.51.100.1", "alice") {
		t.Fatal("account not blocked after repeated failures")
	}
	if !th.loginBlocked("203.0.113.9", "bob") {
		t.Fatal("address not blocked after repeated failures")
	}
	for i := 0; i < ldapThrottleBurst; i++ {
		th.loginFailed("127.0.0.1", "carol")
	}
	if th.loginBlocked("127.0.0.1", "dave") {
		t.Fatal("local console address must not be blocked as a whole")
	}
}

// Reject revoked tokens locally and after peer refresh.
func TestWebLogoutRevokesToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	obj, disks, err := prepareErasure(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer removeRoots(disks)
	defer setObjectLayer(newObjectLayerFn())
	setObjectLayer(obj)
	prev := globalWebRevoked
	defer func() { globalWebRevoked = prev }()
	globalWebRevoked = &webRevocations{revoked: map[string]int64{}}

	token, err := authenticateWeb(globalActiveCred.AccessKey, globalActiveCred.SecretKey)
	if err != nil {
		t.Fatal(err)
	}
	if !isAuthTokenValid(token) {
		t.Fatal("fresh token rejected")
	}
	if err := globalWebRevoked.revoke(ctx, obj, token, UTCNow().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if isAuthTokenValid(token) {
		t.Fatal("token still valid after sign-out")
	}
	// Simulate a peer refreshing revocations from storage.
	globalWebRevoked = &webRevocations{revoked: map[string]int64{}}
	if isAuthTokenValid(token) {
		t.Fatal("token still valid on a node that did not handle the sign-out")
	}
	other, _ := authenticateWeb(globalActiveCred.AccessKey, globalActiveCred.SecretKey)
	if other != token && !isAuthTokenValid(other) {
		t.Fatal("sign-out revoked an unrelated session")
	}
}

// Reject unsupported write preconditions before modifying data.
func TestWriteIfMatchRefused(t *testing.T) {
	r := httptest.NewRequest(http.MethodPut, "/bucket/key", nil)
	r.Header.Set("If-Match", `"d41d8cd98f00b204e9800998ecf8427e"`)
	if _, err := noOverwriteRequested(r); err == nil {
		t.Fatal("If-Match on PUT was accepted and would be ignored")
	}
}

// Reject GetObjectAttributes without serving object data.
func TestObjectAttributesNotServedAsGetObject(t *testing.T) {
	for _, r := range rejectedAPIs {
		if r.api == "attributes" && r.path != "" {
			return
		}
	}
	t.Fatal("GET /bucket/key?attributes is routed to GetObject")
}

// Return 403 for unsigned headers.
func TestUnsignedHeadersStatus(t *testing.T) {
	if got := errorCodes.ToAPIErr(ErrUnsignedHeaders).HTTPStatusCode; got != http.StatusForbidden {
		t.Fatalf("status = %d", got)
	}
}

// Require exact case for POST policy fields.
func TestPostPolicyFieldCase(t *testing.T) {
	for _, doc := range []string{
		`{"expiration":"2030-01-01T00:00:00.000Z","CONDITIONS":[["eq","$key","a"]]}`,
		`{"EXPIRATION":"2030-01-01T00:00:00.000Z","conditions":[["eq","$key","a"]]}`,
	} {
		if _, err := parsePostPolicyForm(strings.NewReader(doc)); err == nil {
			t.Errorf("accepted %s", doc)
		}
	}
	if _, err := parsePostPolicyForm(strings.NewReader(`{"expiration":"2030-01-01T00:00:00.000Z","conditions":[["eq","$key","a"]]}`)); err != nil {
		t.Fatal(err)
	}
}
