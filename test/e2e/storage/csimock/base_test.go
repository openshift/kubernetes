/*
Copyright 2026 The Kubernetes Authors.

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

package csimock

import (
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestFormatContainerState(t *testing.T) {
	t.Parallel()

	startedAt := metav1.Date(2025, time.March, 4, 5, 6, 7, 0, time.UTC)
	finishedAt := metav1.Date(2025, time.March, 4, 5, 6, 9, 0, time.UTC)

	tests := []struct {
		name     string
		state    v1.ContainerState
		expected string
	}{
		{
			name:     "empty state",
			state:    v1.ContainerState{},
			expected: "<none>",
		},
		{
			name: "waiting container reports only the reason",
			state: v1.ContainerState{
				Waiting: &v1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "secret output"},
			},
			expected: `waiting(reason: "ImagePullBackOff")`,
		},
		{
			name: "running container reports the start time",
			state: v1.ContainerState{
				Running: &v1.ContainerStateRunning{StartedAt: startedAt},
			},
			expected: "running(startedAt: 2025-03-04T05:06:07Z)",
		},
		{
			name: "terminated container reports the exit code and times but not the message",
			state: v1.ContainerState{
				Terminated: &v1.ContainerStateTerminated{
					Reason:     "Error",
					Message:    "secret output",
					ExitCode:   2,
					Signal:     9,
					StartedAt:  startedAt,
					FinishedAt: finishedAt,
				},
			},
			expected: `terminated(reason: "Error", exitCode: 2, signal: 9, startedAt: 2025-03-04T05:06:07Z, finishedAt: 2025-03-04T05:06:09Z)`,
		},
		{
			name: "terminated container without timestamps",
			state: v1.ContainerState{
				Terminated: &v1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137},
			},
			expected: `terminated(reason: "OOMKilled", exitCode: 137, signal: 0, startedAt: <none>, finishedAt: <none>)`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if actual := formatContainerState(test.state); actual != test.expected {
				t.Errorf("formatContainerState() = %q, expected %q", actual, test.expected)
			}
		})
	}
}

func TestFormatMetaTime(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		time     *metav1.Time
		expected string
	}{
		{
			name:     "nil time",
			time:     nil,
			expected: "<none>",
		},
		{
			name:     "zero time",
			time:     &metav1.Time{},
			expected: "<none>",
		},
		{
			name:     "time is rendered in UTC",
			time:     &metav1.Time{Time: time.Date(2025, time.March, 4, 7, 6, 7, 0, time.FixedZone("CEST", 2*60*60))},
			expected: "2025-03-04T05:06:07Z",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if actual := formatMetaTime(test.time); actual != test.expected {
				t.Errorf("formatMetaTime() = %q, expected %q", actual, test.expected)
			}
		})
	}
}
