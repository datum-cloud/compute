// SPDX-License-Identifier: AGPL-3.0-only

package remote

// Values the tests share, so each is spelled once.
const (
	testDefault        = "default"
	testLocation       = "us-central-1"
	testDockerfile     = "Dockerfile"
	testMainGo         = "main.go"
	testDockerignore   = ".dockerignore"
	testDockerfileBody = "FROM scratch\n"
	testMainGoBody     = "package main\n"
	testProdDockerfile = "Dockerfile.prod"
	testProdIgnore     = "Dockerfile.prod.dockerignore"
	testSecretFile     = "secret.env"
	testSecretBody     = "TOKEN=hunter2"
	testOtherFile      = "other.txt"
	testPushRef        = "reg-default-us-central-1-0.instances.datum.internal:5000/official/hello:v1"
)
