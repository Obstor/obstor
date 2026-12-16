// Copyright (c) 2026 PGG, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	jwtreq "github.com/golang-jwt/jwt/v4/request"
	"github.com/obstor/obstor/cmd/logger"
)

const (
	webRevokedFile = "config/web-revoked-sessions.json"
	// webRevokedMax caps the stored set of revoked console tokens.
	webRevokedMax = 100000
)

// webRevokedRefresh sets the revocation cache TTL.
var webRevokedRefresh = 10 * time.Second

// webRevocations tracks signed-out tokens until expiration.
type webRevocations struct {
	mu      sync.Mutex
	revoked map[string]int64 // token hash to Unix expiry in seconds
	loaded  time.Time
}

var globalWebRevoked = &webRevocations{revoked: map[string]int64{}}

var errTooManyRevokedSessions = errors.New("too many signed-out sessions are pending expiry")

func webTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// refresh loads live revocations. Caller holds mu.
func (w *webRevocations) refresh(ctx context.Context, objAPI ObjectLayer) {
	now := UTCNow()
	if objAPI != nil {
		if data, err := readConfig(ctx, objAPI, webRevokedFile); err == nil {
			stored := map[string]int64{}
			if json.Unmarshal(data, &stored) == nil {
				for h, exp := range stored {
					w.revoked[h] = exp
				}
			}
		}
	}
	for h, exp := range w.revoked {
		if exp < now.Unix() {
			delete(w.revoked, h)
		}
	}
	w.loaded = time.Now()
}

// revoke blocks a token locally and persists the revocation for peers.
func (w *webRevocations) revoke(ctx context.Context, objAPI ObjectLayer, token string, exp time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.refresh(ctx, objAPI)
	if len(w.revoked) >= webRevokedMax {
		return errTooManyRevokedSessions
	}
	w.revoked[webTokenHash(token)] = exp.Unix()
	if objAPI == nil {
		return nil
	}
	data, err := json.Marshal(w.revoked)
	if err != nil {
		return err
	}
	return saveConfig(ctx, objAPI, webRevokedFile, data)
}

func (w *webRevocations) isRevoked(token string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Since(w.loaded) > webRevokedRefresh {
		w.refresh(GlobalContext, newObjectLayerFn())
	}
	_, ok := w.revoked[webTokenHash(token)]
	return ok
}

// Logout revokes the caller's console session before its token expires.
func (web *webAPIHandlers) Logout(r *http.Request, args *WebGenericArgs, reply *WebGenericRep) error {
	ctx := newWebContext(r, args, "WebLogout")
	claims, _, authErr := webRequestAuthenticate(r)
	if authErr != nil {
		return toJSONError(ctx, authErr)
	}
	token, err := jwtreq.AuthorizationHeaderExtractor.ExtractToken(r)
	if err != nil {
		return toJSONError(ctx, errWebTokenInvalid)
	}
	exp, _ := claims.MapClaims["exp"].(float64)
	if err := globalWebRevoked.revoke(ctx, web.ObjectAPI(), token, time.Unix(int64(exp), 0)); err != nil {
		logger.LogIf(ctx, err)
		return toJSONError(ctx, err)
	}
	reply.UIVersion = Version
	return nil
}
