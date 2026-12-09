/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package integrationdiag emits single-line phase markers for diagnosing
// integration test timing. Markers are written through the test's own logger,
// so `go test -json` attributes each one to the test that was running.
package integrationdiag

import (
	"fmt"
	"strings"
	"time"
)

// Prefix identifies marker text; the version lets parsers reject unknown formats.
// Loggers prepend their own decoration (go test's file:line, ktesting's klog
// header), so parsers must search for it anywhere in a line.
const Prefix = "INTEGRATION-DIAG v1"

// Logger is the subset of testing.TB that markers need.
type Logger interface {
	Helper()
	Logf(format string, args ...any)
}

// Phase logs "INTEGRATION-DIAG v1 phase=<phase> unix_ns=<now> [since_s=<s>] [key=value ...]".
//
// since is the start of the enclosing operation; a zero value omits since_s.
// kv holds key/value pairs; an unpaired trailing key is dropped.
// Diagnostics must never change test behavior: Logf panics if the test has
// already completed (teardown can run from a context.AfterFunc goroutine), so
// that panic is swallowed here.
func Phase(logger Logger, phase string, since time.Time, kv ...any) {
	defer func() { _ = recover() }()
	logger.Helper()
	logger.Logf("%s", format(time.Now(), phase, since, kv...))
}

func format(now time.Time, phase string, since time.Time, kv ...any) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s phase=%s unix_ns=%d", Prefix, phase, now.UnixNano())
	if !since.IsZero() {
		fmt.Fprintf(&b, " since_s=%.3f", now.Sub(since).Seconds())
	}
	for i := 0; i+1 < len(kv); i += 2 {
		fmt.Fprintf(&b, " %v=%v", kv[i], kv[i+1])
	}
	return b.String()
}
