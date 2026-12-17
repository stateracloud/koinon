// SPDX-License-Identifier: Apache-2.0

package execution

import (
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SandboxWaitCause names why a sandbox never became ready (ADR 0066 amendment 2026-10-28; crash_loop and the sandbox observer, ADR 0078). A fixed
// set: it is a metric label.
type SandboxWaitCause string

const (
	WaitCauseImagePull SandboxWaitCause = "image_pull"
	WaitCauseAdmission SandboxWaitCause = "admission"
	WaitCauseNoNodes   SandboxWaitCause = "no_nodes"
	WaitCauseCrashLoop SandboxWaitCause = "crash_loop"
	// WaitCauseContainerCreate is a container the kubelet cannot create: a missing Secret or ConfigMap it
	// mounts, an invalid setting, a runtime that refuses it.
	WaitCauseContainerCreate SandboxWaitCause = "container_create"
	WaitCauseUnknown         SandboxWaitCause = "unknown"
)

// NoWorkerRoomReason is the sandbox row's reason while no Substrate worker has room for the sandbox
// (Substrate refuses ResumeActor with ResourceExhausted, ADR 0020 amendment 2026-11-30). The reconciler is
// the only writer of the row and of this reason; it clears with the next record of the sandbox.
const NoWorkerRoomReason = "NoWorkerRoom"

// noWorkerRoomLower is NoWorkerRoomReason as ClassifySandboxWait compares it (lowercase).
const noWorkerRoomLower = "noworkerroom"

// WaitCauses lists every cause, for pre-initialising metric labels.
var WaitCauses = []SandboxWaitCause{WaitCauseImagePull, WaitCauseAdmission, WaitCauseNoNodes, WaitCauseCrashLoop, WaitCauseContainerCreate, WaitCauseUnknown}

var (
	imagePullReasons = []string{"errimagepull", "imagepullbackoff", "invalidimagename", "errimageneverpull"}
	imagePullText    = []string{
		"imagepullbackoff", "errimagepull", "failed to pull image", "pull access denied",
		"manifest unknown", "image not found",
	}
	admissionText = []string{
		"admission webhook", "validatingadmissionpolicy", "denied request",
		"denied the request", "exceeded quota", "violates podsecurity",
	}
	crashLoopReasons = []string{"crashloopbackoff"}
	crashLoopText    = []string{"crashloopbackoff"}
	// The kubelet reasons for a container it could not create (CreateContainerConfigError: a Secret or
	// ConfigMap reference or a setting; CreateContainerError: the runtime refused), and RunContainerError.
	containerCreateReasons = []string{"createcontainererror", "createcontainerconfigerror", "runcontainererror"}
	noNodesText            = []string{
		"nodes are available", "unschedulable", "insufficient cpu", "insufficient memory",
		"untolerated taint", "didn't match pod's node affinity",
	}
)

// ClassifySandboxWait names the cause from the latest condition's reason and message. The reason is
// matched exactly and the message by substring, both ignoring case; the first matching rule wins.
func ClassifySandboxWait(reason, message string) SandboxWaitCause {
	r, m := strings.ToLower(strings.TrimSpace(reason)), strings.ToLower(message)
	switch {
	case containsExact(imagePullReasons, r) || containsAny(m, imagePullText):
		return WaitCauseImagePull
	case containsAny(m, admissionText):
		return WaitCauseAdmission
	case r == noWorkerRoomLower || r == "unschedulable" || containsAny(m, noNodesText):
		return WaitCauseNoNodes
	case containsExact(crashLoopReasons, r) || containsAny(m, crashLoopText):
		return WaitCauseCrashLoop
	case containsExact(containerCreateReasons, r):
		return WaitCauseContainerCreate
	}
	return WaitCauseUnknown
}

// Describe is the plain-words cause for messages.
func (c SandboxWaitCause) Describe() string {
	switch c {
	case WaitCauseImagePull:
		return "the image could not be pulled"
	case WaitCauseAdmission:
		return "the cluster's admission policy refused the sandbox"
	case WaitCauseNoNodes:
		return "no node can run the sandbox"
	case WaitCauseCrashLoop:
		return "a container in the sandbox keeps crashing"
	case WaitCauseContainerCreate:
		return "a container in the sandbox could not be created"
	}
	return "the cause is unknown"
}

func containsExact(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// RowWaitCause is the cause that the API shows for an agent from its sandbox row's reason, or "" when the
// row says nothing to show. Only the no-worker-room reason is shown today; another cause joins here.
func RowWaitCause(reason string) SandboxWaitCause {
	if reason == NoWorkerRoomReason {
		return WaitCauseNoNodes
	}
	return ""
}

// NoCapacity reports whether a backend error says that no worker has room now: Substrate answers
// ResourceExhausted, or FailedPrecondition for an actor that is larger than every eligible worker (see
// actorLargerThanEveryWorker). The error still matches [ErrUnavailable] (retrying later may succeed).
func NoCapacity(err error) bool {
	return err != nil && (status.Code(err) == codes.ResourceExhausted || actorLargerThanEveryWorker(err))
}

// actorLargerThanEveryWorker reports the refusal of a resume of an actor that is larger than every eligible
// worker, even an empty one (Substrate v1.1.0 ateapi workflow_resume.go errActorDoesNotFit, upstream #3600; v1.0.1
// answered ResourceExhausted). It is a wait for a larger worker, not a refusal of the request. Only
// FailedPrecondition with that message matches; every other FailedPrecondition stays a precondition failure.
func actorLargerThanEveryWorker(err error) bool {
	s, ok := status.FromError(err)
	return ok && s.Code() == codes.FailedPrecondition && strings.Contains(s.Message(), "the actor is larger than every eligible worker")
}
