#!/bin/bash -e
#
#  Mint (C) 2017 Minio, Inc.
# PGG Obstor, (C) 2021-2026 PGG, Inc.
#
#  Licensed under the Apache License, Version 2.0 (the "License");
#  you may not use this file except in compliance with the License.
#  You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
#  Unless required by applicable law or agreed to in writing, software
#  distributed under the License is distributed on an "AS IS" BASIS,
#  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#  See the License for the specific language governing permissions and
#  limitations under the License.
#

set -euo pipefail
cd "$TESTS_RUN_CORE_DIR/obstor-go"

sdk_module=github.com/obstor/obstor-go/v7
go mod download "$sdk_module"
sdk_dir="$(go list -mod=readonly -m -f '{{.Dir}}' "$sdk_module")"

# Insert the local test after the SDK's versioning test call.
sed '/^[[:space:]]*testStatObjectWithVersioning()[[:space:]]*$/a\
		testBucketVersioningExcludedPrefixes()
' "$sdk_dir/functional_tests.go" >main.go
sed -n '/^func testBucketVersioningExcludedPrefixes(/,$p' versioning_test.go >>main.go

CGO_ENABLED=0 go build -mod=readonly --ldflags "-s -w" -o obstor-go main.go
