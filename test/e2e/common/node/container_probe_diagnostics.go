/*
Copyright 2025 The Kubernetes Authors.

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

package node

import (
	"strconv"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
)

// Failure diagnostics for the restartable init container readiness-on-
// termination probe test, "[Feature:SidecarContainers] Probing restartable
// init container should mark readiness on pods to false and disable liveness
// probes while pod is in progress of terminating".
//
// That test deletes a Pod and then waits, through an informer, for the Pod to
// stop being ready. When that wait gives up, the only thing reported is
// "timeout to wait pod status ready": the informer observed Pod objects the
// whole time, but none of them is kept, and by the time the failure surfaces
// the namespace is already being torn down, so nothing can be read back. The
// recorder below keeps the last Pod the informer handed to the wait condition,
// rendered as a fixed set of sanitized fields, so a timeout can be diagnosed
// from the artifacts of the run that produced it.
//
// The other waitForPodStatusByInformer call sites are deliberately left alone:
// this is scoped to the one test being diagnosed.
//
// Deliberate limits:
//   - Nothing is read from the cluster. The snapshot is built from the Pod
//     object the wait condition was already given, so the diagnostics add no
//     API traffic and cannot observe anything the test did not already observe.
//   - Only an explicit allowlist of status fields is ever rendered: Pod phase,
//     whether a deletion timestamp is set, the PodReady condition's status,
//     reason and last transition time, and per container the name, readiness,
//     state and restart count. Whole objects, the Pod spec, annotations,
//     labels, environment, service accounts, images, IPs, node and host names,
//     events and every free-form message - including condition and container
//     state messages - are never copied or logged.
//   - The rendered output is bounded: the number of container entries is
//     capped per container kind and every value is constrained to a short
//     plain token, so one line stays in the low kilobytes however large the
//     observed Pod is. Exactly one line is emitted, and only on failure.
//   - Recording is passive. It never fails the spec, never changes what the
//     wait condition decides and never alters the original failure.

const (
	// podReadinessDiagnosticMaxContainers bounds how many container entries a
	// single snapshot reports. The bound is applied per kind, so that a Pod
	// with many init containers cannot push the regular containers out of the
	// snapshot, and the total is twice this number.
	podReadinessDiagnosticMaxContainers = 8
	// podReadinessDiagnosticMaxValueLength bounds a single rendered value.
	podReadinessDiagnosticMaxValueLength = 128

	// podReadinessTimestampLayout renders a condition transition time. The
	// literal trailing Z is correct, and time.RFC3339 is not used, because the
	// value is converted to UTC first and a fixed-width suffix keeps the field
	// layout stable.
	podReadinessTimestampLayout = "2006-01-02T15:04:05Z"

	// podReadinessValueRedacted replaces a value that is not a plain token.
	podReadinessValueRedacted = "redacted"
	// podReadinessValueTruncatedSuffix marks a value that was cut to length.
	podReadinessValueTruncatedSuffix = "+truncated"

	// podReadinessDiagnosticLogPrefix marks every line emitted here so the
	// fields are easy to find in a CI artifact.
	podReadinessDiagnosticLogPrefix = "last observed pod readiness diagnostics:"
	// podReadinessDiagnosticNoneObserved is logged when the wait failed without
	// the informer ever delivering a Pod to the condition.
	podReadinessDiagnosticNoneObserved = "no pod was observed by the informer"

	// Values of the "deletionTimestamp" field. Only the presence of the
	// timestamp is reported; the timestamp itself is not needed to tell
	// whether termination had started.
	podReadinessDeletionTimestampSet   = "set"
	podReadinessDeletionTimestampUnset = "unset"

	// podReadinessConditionAbsent is the status reported when the Pod carries
	// no PodReady condition at all, which is not the same as a false one.
	podReadinessConditionAbsent = "absent"

	// podReadinessOmittedKeyPrefix prefixes the per kind count of container
	// statuses the bound dropped, so the key reads containersOmitted.init
	// rather than stuttering on the kind value.
	podReadinessOmittedKeyPrefix = "containersOmitted."

	// podReadinessPhaseUnknown is reported for a Pod observed before its phase
	// is set, so that the phase field is always present in a rendered line.
	podReadinessPhaseUnknown = "unknown"

	// Values of the per container "kind" field.
	podReadinessContainerKindInit    = "init"
	podReadinessContainerKindRegular = "container"

	// Values of the per container "state" field: the name of the container
	// state, with none of the free-form text it carries.
	podReadinessContainerStateWaiting    = "Waiting"
	podReadinessContainerStateRunning    = "Running"
	podReadinessContainerStateTerminated = "Terminated"
	// podReadinessContainerStateUnknown is reported for a container status
	// whose state is not one of the three documented ones.
	podReadinessContainerStateUnknown = "unknown"
)

// podReadinessDiagnostic is the sanitized view of one observed Pod. Adding a
// field here is the only way to widen what these diagnostics can emit.
type podReadinessDiagnostic struct {
	phase                      string
	deletionTimestamp          string
	readyConditionStatus       string
	readyConditionReason       string
	readyConditionTransitioned string
	containers                 []podReadinessContainerDiagnostic
	// omittedByKind counts the container statuses dropped by the per kind
	// bound, keyed by the "kind" value they would have been reported under.
	omittedByKind map[string]int
}

// String renders the snapshot as a sequence of key=value fields in a fixed
// order. The phase, the deletion timestamp and the readiness condition status
// are always present; the two remaining condition fields are omitted when the
// observed condition does not set them.
func (d podReadinessDiagnostic) String() string {
	parts := []string{renderPodReadinessFields([]podReadinessField{
		{key: "phase", value: d.phase},
		{key: "deletionTimestamp", value: d.deletionTimestamp},
		{key: "readyConditionStatus", value: d.readyConditionStatus},
		{key: "readyConditionReason", value: d.readyConditionReason},
		{key: "readyConditionLastTransitionTime", value: d.readyConditionTransitioned},
	})}
	for _, container := range d.containers {
		parts = append(parts, "["+container.String()+"]")
	}
	// Report the omissions in the same order the kinds are collected in, so
	// the line stays stable across runs.
	for _, kind := range []string{podReadinessContainerKindInit, podReadinessContainerKindRegular} {
		if omitted := d.omittedByKind[kind]; omitted > 0 {
			parts = append(parts, podReadinessOmittedKeyPrefix+kind+"="+strconv.Itoa(omitted))
		}
	}
	return strings.Join(parts, " ")
}

// podReadinessContainerDiagnostic is the sanitized view of one container
// status. The waiting and terminated reasons and messages are omitted on
// purpose: the state name, readiness and restart count are what distinguish a
// Pod that stopped reporting readiness from one that never did, and the
// reasons carry runtime-supplied free-form text.
type podReadinessContainerDiagnostic struct {
	kind         string
	name         string
	ready        bool
	state        string
	restartCount int32
}

func (d podReadinessContainerDiagnostic) String() string {
	return renderPodReadinessFields([]podReadinessField{
		{key: "kind", value: d.kind},
		{key: "name", value: d.name},
		{key: "ready", value: strconv.FormatBool(d.ready)},
		{key: "state", value: d.state},
		{key: "restartCount", value: strconv.FormatInt(int64(d.restartCount), 10)},
	})
}

// podReadinessField is one rendered key/value pair. Pairing them in a struct
// keeps the key next to its value at the single call site of each diagnostic
// type, so a mismatched pair is a compile error.
type podReadinessField struct {
	key   string
	value string
}

// renderPodReadinessFields joins the fields that have a value, in the order
// they are given, so the layout of a diagnostic line is fixed. Every value
// passes through sanitizePodReadinessValue, which is the single point where
// what may be written is decided.
func renderPodReadinessFields(fields []podReadinessField) string {
	parts := make([]string, 0, len(fields))
	for _, field := range fields {
		value := sanitizePodReadinessValue(field.value)
		if value == "" {
			continue
		}
		parts = append(parts, field.key+"="+value)
	}
	return strings.Join(parts, " ")
}

// sanitizePodReadinessValue constrains a value to a short plain token.
//
// Most values rendered here are constants from this file, names, timestamps or
// numbers, but a few are not under its control. PodCondition.Reason is
// documented only as a "unique, one-word, CamelCase reason", with no format
// enforced by the API and nothing stopping a controller from writing something
// else, and a container name is only as well formed as the object the informer
// delivered. Rather than trust either, a value that is not a plain token is
// replaced whole, so no byte of an unexpected value reaches the log and
// nothing can break the one-field-per-space layout of a diagnostic line.
func sanitizePodReadinessValue(value string) string {
	if value == "" {
		return ""
	}
	if !isPlainPodReadinessToken(value) {
		return podReadinessValueRedacted
	}
	if len(value) > podReadinessDiagnosticMaxValueLength {
		return value[:podReadinessDiagnosticMaxValueLength] + podReadinessValueTruncatedSuffix
	}
	return value
}

// isPlainPodReadinessToken reports whether value is made only of the
// characters that object names, RFC3339 timestamps, enumerated reasons and
// numbers consist of. Anything else, including whitespace and non-ASCII text,
// is not a value this package expects to emit.
func isPlainPodReadinessToken(value string) bool {
	for _, character := range value {
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9':
		case character == '-', character == '_', character == '.',
			character == ':', character == '/', character == '+':
		default:
			return false
		}
	}
	return true
}

// newPodReadinessDiagnostic copies the allowlisted status fields out of an
// observed Pod. It reads only pod.Status and the presence of the deletion
// timestamp, and it copies values rather than retaining the Pod, so the
// snapshot stays valid after the object is gone.
func newPodReadinessDiagnostic(pod *v1.Pod) podReadinessDiagnostic {
	diagnostic := podReadinessDiagnostic{
		phase:                podReadinessPhaseUnknown,
		deletionTimestamp:    podReadinessDeletionTimestampUnset,
		readyConditionStatus: podReadinessConditionAbsent,
		omittedByKind:        map[string]int{},
	}
	if pod.Status.Phase != "" {
		diagnostic.phase = string(pod.Status.Phase)
	}
	if pod.DeletionTimestamp != nil {
		diagnostic.deletionTimestamp = podReadinessDeletionTimestampSet
	}
	if condition := podutil.GetPodReadyCondition(pod.Status); condition != nil {
		diagnostic.readyConditionStatus = string(condition.Status)
		diagnostic.readyConditionReason = condition.Reason
		if !condition.LastTransitionTime.IsZero() {
			diagnostic.readyConditionTransitioned = condition.LastTransitionTime.UTC().Format(podReadinessTimestampLayout)
		}
	}

	for _, group := range []struct {
		kind     string
		statuses []v1.ContainerStatus
	}{
		{kind: podReadinessContainerKindInit, statuses: pod.Status.InitContainerStatuses},
		{kind: podReadinessContainerKindRegular, statuses: pod.Status.ContainerStatuses},
	} {
		reported := 0
		for _, status := range group.statuses {
			if reported >= podReadinessDiagnosticMaxContainers {
				diagnostic.omittedByKind[group.kind]++
				continue
			}
			reported++
			diagnostic.containers = append(diagnostic.containers, podReadinessContainerDiagnostic{
				kind:         group.kind,
				name:         status.Name,
				ready:        status.Ready,
				state:        podReadinessContainerState(status.State),
				restartCount: status.RestartCount,
			})
		}
	}
	return diagnostic
}

// podReadinessContainerState reports the name of the state a container is in.
// Only the name is kept: the reasons and messages inside the state are
// runtime-supplied free-form text and are not part of the allowlist.
func podReadinessContainerState(state v1.ContainerState) string {
	switch {
	case state.Waiting != nil:
		return podReadinessContainerStateWaiting
	case state.Running != nil:
		return podReadinessContainerStateRunning
	case state.Terminated != nil:
		return podReadinessContainerStateTerminated
	default:
		return podReadinessContainerStateUnknown
	}
}

// podReadinessDiagnosticRecorder keeps the sanitized snapshot of the last Pod
// an informer-driven wait observed. The informer delivers objects on its own
// goroutine while the test goroutine reads the result after the wait returns,
// so access is guarded.
type podReadinessDiagnosticRecorder struct {
	mutex    sync.Mutex
	observed bool
	last     podReadinessDiagnostic
}

// record stores the sanitized snapshot of pod, replacing any earlier one. A
// nil Pod is ignored so a malformed informer event cannot drop the last good
// snapshot.
func (r *podReadinessDiagnosticRecorder) record(pod *v1.Pod) {
	if pod == nil {
		return
	}
	diagnostic := newPodReadinessDiagnostic(pod)
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.observed = true
	r.last = diagnostic
}

// summary returns the log line for the last observed Pod, or a fixed note when
// the wait ended without the informer delivering one.
func (r *podReadinessDiagnosticRecorder) summary() string {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if !r.observed {
		return podReadinessDiagnosticLogPrefix + " " + podReadinessDiagnosticNoneObserved
	}
	return podReadinessDiagnosticLogPrefix + " " + r.last.String()
}
