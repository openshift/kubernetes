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

package integrationdiag

import (
	"fmt"
	"regexp"
	"testing"
	"time"
)

// The call sites pass testing.TB-derived values; keep them assignable.
var _ Logger = testing.TB(nil)

type recorder struct {
	lines []string
	panic bool
}

func (r *recorder) Helper() {}

func (r *recorder) Logf(format string, args ...any) {
	if r.panic {
		panic("Log in goroutine after test has completed")
	}
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

func TestFormat(t *testing.T) {
	start := time.Unix(100, 0)
	now := start.Add(1500 * time.Millisecond)
	got := format(now, "apiserver-health-ok", start, "attempts", 7)
	want := fmt.Sprintf("INTEGRATION-DIAG v1 phase=apiserver-health-ok unix_ns=%d since_s=1.500 attempts=7", now.UnixNano())
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := format(now, "apiserver-start", time.Time{}); got != fmt.Sprintf("INTEGRATION-DIAG v1 phase=apiserver-start unix_ns=%d", now.UnixNano()) {
		t.Fatalf("zero since must omit since_s: %q", got)
	}
	if got := format(now, "x", time.Time{}, "attempts", 3, "dangling"); got != fmt.Sprintf("INTEGRATION-DIAG v1 phase=x unix_ns=%d attempts=3", now.UnixNano()) {
		t.Fatalf("unpaired trailing key must be dropped: %q", got)
	}
}

func TestPhase(t *testing.T) {
	r := &recorder{}
	Phase(r, "cleanup-end", time.Now().Add(-time.Second))
	if len(r.lines) != 1 || !regexp.MustCompile(`^INTEGRATION-DIAG v1 phase=cleanup-end unix_ns=\d+ since_s=\d+\.\d{3}$`).MatchString(r.lines[0]) {
		t.Fatalf("unexpected marker: %q", r.lines)
	}
	// A Logf panic after test completion must not escape.
	Phase(&recorder{panic: true}, "apiserver-teardown-end", time.Time{})
}
