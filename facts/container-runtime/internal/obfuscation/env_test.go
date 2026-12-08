// Copyright 2015-2026 Bleemeo
//
// bleemeo.com an infrastructure monitoring solution in the Cloud
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package obfuscation

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestObfuscateEnv(t *testing.T) {
	t.Parallel()

	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"MINIO_PUBKEY=ssh-ed25519 AAAA",
		"MYSQL_ROOT_PASSWORD=S3cr3t",
		"MYSQL_PWD=S3cr3t",
		"RABBITMQ_DEFAULT_PASS=S3cr3t",
		"DB_PASS=S3cr3t",
		"DB_CREDENTIALS=app:S3cr3t",
		"DOCKER_AUTH_CONFIG={\"auths\":{}}",
		"EMPTY_PASSWORD=",
		"NOT_A_VARIABLE",
		"DATABASE_URL=postgres://app:S3cr3t@db:5432/app?sslmode=disable",
		"REDIS_URL=redis://:S3cr3t@redis:6379/0",
		"JDBC_URL=jdbc:postgresql://db/app?user=app&password=S3cr3t",
		"SERVICE_URL=https://user@example.com/path",
		"NOTIFY_URL=https://hooks.example.com/send?pwd=S3cr3t&to=ops",
		"WEBHOOK_URL=https://hooks.example.com/send?auth=S3cr3t",
	}

	want := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"MINIO_PUBKEY=ssh-ed25519 AAAA",
		"MYSQL_ROOT_PASSWORD=*****",
		"MYSQL_PWD=*****",
		"RABBITMQ_DEFAULT_PASS=*****",
		"DB_PASS=*****",
		"DB_CREDENTIALS=*****",
		"DOCKER_AUTH_CONFIG=*****",
		"EMPTY_PASSWORD=",
		"NOT_A_VARIABLE",
		"DATABASE_URL=postgres://app:*****@db:5432/app?sslmode=disable",
		"REDIS_URL=redis://:*****@redis:6379/0",
		"JDBC_URL=jdbc:postgresql://db/app?user=app&password=*****",
		"SERVICE_URL=https://user@example.com/path",
		"NOTIFY_URL=https://hooks.example.com/send?pwd=*****&to=ops",
		"WEBHOOK_URL=https://hooks.example.com/send?auth=*****",
	}

	ObfuscateEnv(env)

	if diff := cmp.Diff(want, env); diff != "" {
		t.Fatalf("unexpected env (-want +got):\n%s", diff)
	}
}
