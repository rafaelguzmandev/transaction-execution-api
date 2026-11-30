// Package e2e holds the end-to-end tests (build tag e2e). They run against
// the real docker compose stack (api + postgres + wiremock) started by
// `make e2e`, which also tears it down afterwards.
package e2e
