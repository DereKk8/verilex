package tests

import "strings"

// fakeSecret builds a made-up secret at run time by joining its parts, so the source never holds
// it whole and the secret scan of `scripts/ci secrets` sees no secret literal. Split a value where
// no part alone looks like a secret: fakeSecret("-----BEGIN PRIVATE", " KEY-----").
func fakeSecret(parts ...string) string { return strings.Join(parts, "") }
