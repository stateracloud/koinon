// SPDX-License-Identifier: Apache-2.0

package fakeate

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/guestauth"
)

// verifierOf builds the guest front's token check from a template's environment, or nil when the
// template has no valid keys.
func verifierOf(tmpl *ateapiv1.ActorTemplate) *guestauth.Verifier {
	for _, ctr := range tmpl.GetContainers() {
		for _, e := range ctr.GetEnv() {
			if e.GetName() != guestauth.VerifyKeysEnv {
				continue
			}
			keys, err := guestauth.DecodeKeys(e.GetValue())
			if err != nil {
				return nil
			}
			v, err := guestauth.NewVerifier(keys)
			if err != nil {
				return nil
			}
			return v
		}
	}
	return nil
}

// snapState is the guest state a snapshot holds (issue #1481).
type snapState struct {
	files map[string][]byte
	dead  bool
}

// actor is an actor and its guest.
type actor struct {
	meta *ateapiv1.ResourceMetadata
	// template and sourceTag carry the atespace of the ref, which may be another atespace (a PUBLISHED tag, or a
	// template of another atespace). The zero sourceTag means that the actor was not made from a tag.
	template  key
	sourceTag key
	// homeLost is set when the tag that the actor borrows was deleted (DeleteTag): the actor is unrecoverable.
	homeLost  bool
	state     ateapiv1.ActorState
	crash     string
	snapshots []*ateapiv1.Snapshot
	// snapState is what each snapshot holds, by snapshot UID: the guest files and whether the front was
	// dead when it was taken. RevertActor brings it back, as Substrate does for a memory snapshot.
	snapState map[string]snapState
	// lateResumes is how many more suspends a late router request undoes (ResumeAfterSuspends).
	lateResumes int
	// failGetsAfterSuspend arms failGets at the next SuspendActor (FailGetActorsAfterSuspend).
	failGetsAfterSuspend int
	// failGets is how many more GetActor calls fail with Unavailable.
	failGets int
	// refuseUpdate is the code the next UpdateActor fails with (RefuseNextUpdateActor); OK is none.
	refuseUpdate codes.Code
	// noMemory makes the next resume a resume without memory (ResumeNextWithoutMemory).
	noMemory bool

	// the guest: it survives a suspend, as the memory of a snapshotted VM does
	// auth is the guest front's token check (internal/guestauth, issue #1309), from the template's
	// public keys. Nil refuses every guest call, as a front without keys does not start.
	auth    *guestauth.Verifier
	procs   map[string]*fproc
	started [][]string // every command the guest was asked to start, as sent
	files   map[string][]byte
	nextPID int

	smu       sync.Mutex
	failOut   int           // the next output streams that fail at once with Unavailable
	failWrite int           // the next tar upload streams that end with Unavailable at their close message
	lagExits  int           // the next processes that publish their exit exitLag late (LagNextExits)
	exitLag   time.Duration // how late they publish it; their stdin pipe closes at the exit
	tarEarly  int           // the next tar -x processes that exit 2 before they read stdin
	failClose int           // the next stdin close messages that end with Unavailable
	failRes   int           // the next ResumeActor calls that fail with Unavailable
	failSkip  int           // how many ResumeActor calls work before failRes starts
	// frontDead: pid 1 exited. The actor stays RUNNING and the guest answers nothing (KillFront).
	frontDead bool
	// frontHang: the dead front takes a call and never answers (HangFront).
	frontHang bool
	// routerRefuse: the router answers every guest call of the actor with its own Unavailable (RouterRefuse).
	routerRefuse bool
	// worker is the worker pod of the actor's worker assignment (SetWorker); empty is "worker-0".
	worker string
	// failRevert is how many RevertActor calls fail with ResourceExhausted before one works.
	failRevert int
	// failProbe is how many resumes fail the wakeup probe: the actor ends CRASHED and the call fails
	// with Internal, as Substrate does when the front does not answer.
	failProbe int
	// failPolicyGets is how many GetActorEgressPolicy calls fail with Unavailable.
	failPolicyGets int
	// failPolicyAfterRevert is how many GetActorEgressPolicy calls fail after the next RevertActor works.
	failPolicyAfterRevert int
	streams               map[int]context.CancelFunc
	nextSID               int
}

func (a *actor) dropStreams() {
	a.smu.Lock()
	defer a.smu.Unlock()
	for _, cancel := range a.streams {
		cancel()
	}
}

func (a *actor) addStream(cancel context.CancelFunc) (remove func()) {
	a.smu.Lock()
	defer a.smu.Unlock()
	if a.streams == nil {
		a.streams = map[int]context.CancelFunc{}
	}
	a.nextSID++
	id := a.nextSID
	a.streams[id] = cancel
	return func() {
		a.smu.Lock()
		delete(a.streams, id)
		a.smu.Unlock()
	}
}

func cloneTemplate(t *ateapiv1.ActorTemplate) *ateapiv1.ActorTemplate {
	return proto.Clone(t).(*ateapiv1.ActorTemplate)
}

// borrows reports whether the actor still reads the snapshot of its source tag: it was made from a tag and has not
// been suspended since (Substrate actor.go: the snapshot it is born with is owned by the tag, and its first suspend
// writes one of its own). The caller holds c.mu.
func (a *actor) borrows() bool {
	if a.sourceTag.name == "" {
		return false
	}
	return !slices.ContainsFunc(a.snapshots, func(s *ateapiv1.Snapshot) bool {
		return s.GetOwner() == ateapiv1.SnapshotOwner_SNAPSHOT_OWNER_ACTOR
	})
}

// pb renders the actor. The caller holds c.mu.
func (a *actor) pb() *ateapiv1.Actor {
	st := &ateapiv1.ActorStatus{State: a.state, Snapshots: a.snapshots}
	if a.state == ateapiv1.ActorState_ACTOR_STATE_RUNNING || a.state == ateapiv1.ActorState_ACTOR_STATE_RESUMING {
		worker := a.worker
		if worker == "" {
			worker = "worker-0"
		}
		st.WorkerAssignment = &ateapiv1.WorkerAssignment{WorkerPod: worker}
	}
	if a.state == ateapiv1.ActorState_ACTOR_STATE_CRASHED {
		st.Crash = &ateapiv1.ActorCrash{Message: a.crash}
	}
	out := &ateapiv1.Actor{
		Metadata:      proto.Clone(a.meta).(*ateapiv1.ResourceMetadata),
		ActorTemplate: &ateapiv1.ObjectRef{Atespace: a.template.atespace, Name: a.template.name},
		Status:        proto.Clone(st).(*ateapiv1.ActorStatus),
	}
	if a.sourceTag.name != "" {
		out.SourceTag = &ateapiv1.ObjectRef{Atespace: a.sourceTag.atespace, Name: a.sourceTag.name}
	}
	return out
}

type controlServer struct {
	ateapiv1.UnimplementedControlServer
	c *Cluster
}

func notFound(what, name string) error {
	return status.Errorf(codes.NotFound, "%s %q not found", what, name)
}

func (s *controlServer) CreateAtespace(_ context.Context, r *ateapiv1.CreateAtespaceRequest) (*ateapiv1.Atespace, error) {
	c := s.c
	c.count("CreateAtespace")
	name := r.GetAtespace().GetMetadata().GetName()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.atespaces[name]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "atespace %q exists", name)
	}
	c.atespaces[name] = c.newUID("as")
	return &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name, Uid: c.atespaces[name]}}, nil
}

func (s *controlServer) GetAtespace(_ context.Context, r *ateapiv1.GetAtespaceRequest) (*ateapiv1.Atespace, error) {
	c := s.c
	c.count("GetAtespace")
	name := r.GetAtespace().GetName()
	c.mu.Lock()
	defer c.mu.Unlock()
	uid, ok := c.atespaces[name]
	if !ok {
		return nil, notFound("atespace", name)
	}
	return &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name, Uid: uid}}, nil
}

// ListAtespaces returns every atespace in name order in one page, so a spec for the adopt step can list them.
func (s *controlServer) ListAtespaces(context.Context, *ateapiv1.ListAtespacesRequest) (*ateapiv1.ListAtespacesResponse, error) {
	c := s.c
	c.count("ListAtespaces")
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.atespaces))
	for n := range c.atespaces {
		names = append(names, n)
	}
	slices.Sort(names)
	out := &ateapiv1.ListAtespacesResponse{}
	for _, n := range names {
		out.Atespaces = append(out.Atespaces, &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: n, Uid: c.atespaces[n]}})
	}
	return out, nil
}

func (s *controlServer) CreateActorTemplate(_ context.Context, r *ateapiv1.CreateActorTemplateRequest) (*ateapiv1.ActorTemplate, error) {
	c := s.c
	c.count("CreateActorTemplate")
	t := cloneTemplate(r.GetActorTemplate())
	k := key{t.GetMetadata().GetAtespace(), t.GetMetadata().GetName()}
	// Substrate v1.0.0 refuses a template without resources (seen on a test cluster, issue #1092).
	if t.GetResources() == nil {
		return nil, status.Error(codes.InvalidArgument, "actor_template.resources: Required value")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.atespaces[k.atespace]; !ok {
		return nil, notFound("atespace", k.atespace)
	}
	if _, ok := c.templates[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "template %q exists", k.name)
	}
	t.Metadata.Uid = c.newUID("tpl")
	c.templates[k] = t
	return cloneTemplate(t), nil
}

func (s *controlServer) GetActorTemplate(_ context.Context, r *ateapiv1.GetActorTemplateRequest) (*ateapiv1.ActorTemplate, error) {
	c := s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.templates[key{r.GetActorTemplate().GetAtespace(), r.GetActorTemplate().GetName()}]
	if !ok {
		return nil, notFound("template", r.GetActorTemplate().GetName())
	}
	return cloneTemplate(t), nil
}

func (s *controlServer) ListActorTemplates(_ context.Context, r *ateapiv1.ListActorTemplatesRequest) (*ateapiv1.ListActorTemplatesResponse, error) {
	c := s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	resp := &ateapiv1.ListActorTemplatesResponse{}
	for k, t := range c.templates {
		if k.atespace == r.GetAtespace() {
			resp.ActorTemplates = append(resp.ActorTemplates, cloneTemplate(t))
		}
	}
	return resp, nil
}

var shortName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func (s *controlServer) CreateActor(_ context.Context, r *ateapiv1.CreateActorRequest) (*ateapiv1.Actor, error) {
	c := s.c
	c.count("CreateActor")
	in := r.GetActor()
	k := key{in.GetMetadata().GetAtespace(), in.GetMetadata().GetName()}
	if !shortName.MatchString(k.name) {
		// A resource name is a DNS-1123 label, at most 63 characters (format k8s-short-name, Substrate v1.1.0, 16a64bfc).
		return nil, status.Errorf(codes.InvalidArgument, "metadata.name: %q is not a DNS-1123 label of at most 63 characters", k.name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.atespaces[k.atespace]; !ok {
		return nil, notFound("atespace", k.atespace)
	}
	if _, ok := c.actors[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "actor %q exists", k.name)
	}
	tk := refKey(in.GetActorTemplate(), k.atespace)
	tmpl, ok := c.templates[tk]
	if !ok {
		return nil, notFound("template", tk.name)
	}
	a := &actor{
		meta:     &ateapiv1.ResourceMetadata{Atespace: k.atespace, Name: k.name, Uid: c.newUID("act"), CreateTime: timestamppb.Now()},
		template: tk,
		// Substrate v1.0.0 starts a new actor suspended; ResumeActor boots it (seen on a test cluster,
		// issue #1092). A tag-seeded actor is suspended too: UNVERIFIED, no test cluster has shown it;
		// the driver resumes either way.
		state: ateapiv1.ActorState_ACTOR_STATE_SUSPENDED,
		procs: map[string]*fproc{},
		files: map[string][]byte{},
	}
	if in.GetSourceTag().GetName() != "" {
		// Substrate (actor.go resolveTagSource) reads the tag at the atespace of the ref: a tag of another atespace
		// is allowed when it is PUBLISHED.
		src := refKey(in.GetSourceTag(), k.atespace)
		tag, ok := c.tags[src]
		if !ok {
			return nil, notFound("tag", src.name)
		}
		if tag.GetScope() != ateapiv1.TagScope_TAG_SCOPE_PUBLISHED && src.atespace != k.atespace {
			return nil, status.Error(codes.FailedPrecondition, "Tag is not published outside its Atespace")
		}
		if tag.GetStatus().GetActorTemplateUid() != tmpl.GetMetadata().GetUid() {
			return nil, status.Error(codes.FailedPrecondition, "an actor can only be seeded from a tag of its own template")
		}
		a.sourceTag = src
		a.snapshots = []*ateapiv1.Snapshot{proto.Clone(tag.GetStatus().GetSnapshot()).(*ateapiv1.Snapshot)}
		// A memory snapshot holds the front's pin: the restored guest starts with the source's.
		if v := c.tagAuth[src]; v != nil {
			a.auth = v.Clone()
		}
	}
	if a.auth == nil {
		a.auth = verifierOf(tmpl)
	}
	if arm, ok := c.armed[k]; ok { // FailNextResumesAfter was called before the actor existed
		a.failSkip, a.failRes = arm[0], arm[1]
		delete(c.armed, k)
	}
	c.actors[k] = a
	return a.pb(), nil
}

// bootLocked moves a RESUMING actor to RUNNING after the latency.
func (c *Cluster) bootLocked(k key, a *actor) {
	time.AfterFunc(c.latency(), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.actors[k] == a && a.state == ateapiv1.ActorState_ACTOR_STATE_RESUMING {
			a.state = ateapiv1.ActorState_ACTOR_STATE_RUNNING
		}
	})
}

func (s *controlServer) GetActor(ctx context.Context, r *ateapiv1.GetActorRequest) (*ateapiv1.Actor, error) {
	c := s.c
	c.count("GetActor")
	k := key{r.GetActor().GetAtespace(), r.GetActor().GetName()}
	c.mu.Lock()
	a, ok := c.actors[k]
	if !ok {
		c.mu.Unlock()
		return nil, notFound("actor", k.name)
	}
	if a.failGets > 0 {
		a.failGets--
		c.mu.Unlock()
		return nil, status.Errorf(codes.Unavailable, "actor %q: read failed", k.name)
	}
	pb := a.pb()
	h := c.holds[k]
	delete(c.holds, k)
	c.mu.Unlock()
	if h != nil { // the state is read; the reply waits (HoldNextGetActor)
		close(h.held)
		select {
		case <-h.release:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	return pb, nil
}

func (s *controlServer) SuspendActor(_ context.Context, r *ateapiv1.SuspendActorRequest) (*ateapiv1.SuspendActorResponse, error) {
	c := s.c
	c.count("SuspendActor")
	k := key{r.GetActor().GetAtespace(), r.GetActor().GetName()}
	c.mu.Lock()
	a, ok := c.actors[k]
	if !ok {
		c.mu.Unlock()
		return nil, notFound("actor", k.name)
	}
	switch a.state {
	case ateapiv1.ActorState_ACTOR_STATE_SUSPENDED:
	case ateapiv1.ActorState_ACTOR_STATE_RUNNING:
		// A dead front is suspended like any other: the snapshot holds the broken state and passes.
		// Nobody may suspend before a revert (a spec checks the home and the front after it).
		a.state = ateapiv1.ActorState_ACTOR_STATE_SUSPENDED
		tmpl := c.templates[a.template]
		fid := tmpl.GetSnapshotConfig().GetPreferredFidelity()
		if fid == ateapiv1.SnapshotFidelity_SNAPSHOT_FIDELITY_UNSPECIFIED {
			fid = ateapiv1.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY
		}
		snapUID := c.newUID("snap")
		if a.snapState == nil {
			a.snapState = map[string]snapState{}
		}
		a.snapState[snapUID] = snapState{files: maps.Clone(a.files), dead: a.frontDead}
		a.snapshots = append(a.snapshots, &ateapiv1.Snapshot{
			Uuid: snapUID, Generation: int32(len(a.snapshots) + 1), //nolint:gosec // a few snapshots in a test
			Owner:    ateapiv1.SnapshotOwner_SNAPSHOT_OWNER_ACTOR,
			Fidelity: fid, ActorTemplateUid: tmpl.GetMetadata().GetUid(),
			DurableSnapshot: &ateapiv1.SnapshotStorage{
				State:  ateapiv1.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED,
				Object: &ateapiv1.ObjectSnapshot{SnapshotUri: "fake://" + k.atespace + "/" + k.name + "/" + itoa(len(a.snapshots)+1)},
			},
		})
	default:
		st := a.state
		c.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "actor %q is %s", k.name, st)
	}
	out := a.pb()
	a.failGets, a.failGetsAfterSuspend = a.failGetsAfterSuspend, 0
	if a.lateResumes > 0 && a.state == ateapiv1.ActorState_ACTOR_STATE_SUSPENDED {
		a.lateResumes--
		c.resumes[k]++
		c.resumeLocked(a, ateapiv1.ActorState_ACTOR_STATE_RUNNING)
	}
	dl := c.delays[k]
	if dl != nil && dl.taken {
		delete(c.delays, k)
	} else {
		dl = nil
	}
	c.mu.Unlock()
	a.dropStreams() // the guest connection ends with the VM's pause
	if dl != nil {  // a request that was on the wire lands now, on the suspended actor
		close(dl.release)
		<-dl.landed
	}
	return &ateapiv1.SuspendActorResponse{Actor: out}, nil
}

func (s *controlServer) RevertActor(_ context.Context, r *ateapiv1.RevertActorRequest) (*ateapiv1.RevertActorResponse, error) {
	c := s.c
	c.count("RevertActor")
	k := key{r.GetActor().GetAtespace(), r.GetActor().GetName()}
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.actors[k]
	if !ok {
		return nil, notFound("actor", k.name)
	}
	if a.failRevert > 0 {
		a.failRevert--
		return nil, status.Errorf(codes.ResourceExhausted, "actor %q: no worker has room", k.name)
	}
	// RevertActor accepts a RUNNING or a CRASHED actor (Substrate workflow_revert.go, revertableStates).
	if a.state != ateapiv1.ActorState_ACTOR_STATE_CRASHED && a.state != ateapiv1.ActorState_ACTOR_STATE_RUNNING {
		return nil, status.Errorf(codes.FailedPrecondition, "actor %q is %s", k.name, a.state)
	}
	if len(a.snapshots) == 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "actor %q has no snapshot", k.name)
	}
	// The actor goes back to its newest snapshot: the guest files and the front as they were then.
	snap := a.snapState[a.snapshots[len(a.snapshots)-1].GetUuid()]
	a.files, a.frontDead, a.frontHang = maps.Clone(snap.files), snap.dead, false
	if a.files == nil {
		a.files = map[string][]byte{}
	}
	a.state, a.crash = ateapiv1.ActorState_ACTOR_STATE_SUSPENDED, ""
	if a.failPolicyAfterRevert > 0 {
		a.failPolicyGets, a.failPolicyAfterRevert = a.failPolicyAfterRevert, 0
	}
	a.dropStreams()
	return &ateapiv1.RevertActorResponse{Actor: a.pb()}, nil
}

func (s *controlServer) ResumeActor(_ context.Context, r *ateapiv1.ResumeActorRequest) (*ateapiv1.ResumeActorResponse, error) {
	c := s.c
	c.count("ResumeActor")
	k := key{r.GetActor().GetAtespace(), r.GetActor().GetName()}
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.actors[k]
	if !ok {
		return nil, notFound("actor", k.name)
	}
	if a.homeLost {
		return nil, status.Errorf(codes.DataLoss, "actor %q borrowed the snapshot of tag %q, which was deleted", k.name, a.sourceTag.atespace+"/"+a.sourceTag.name)
	}
	a.smu.Lock()
	failRes := false
	if a.failRes > 0 {
		if a.failSkip > 0 {
			a.failSkip--
		} else {
			a.failRes--
			failRes = true
		}
	}
	a.smu.Unlock()
	if failRes {
		return nil, status.Errorf(codes.Unavailable, "actor %q: resume failed", k.name)
	}
	if a.failProbe > 0 && a.state == ateapiv1.ActorState_ACTOR_STATE_SUSPENDED {
		a.failProbe--
		a.state, a.crash = ateapiv1.ActorState_ACTOR_STATE_CRASHED, "wakeup probe failed: GET /readyz:80"
		return nil, status.Errorf(codes.Internal, "actor %q: wakeup probe failed", k.name)
	}
	resumed := false
	switch a.state {
	case ateapiv1.ActorState_ACTOR_STATE_SUSPENDED:
		if _, ok := c.policies[k]; !ok {
			// Substrate resumes it; its guest then reaches nothing (issue #1444). Specs check the count.
			c.calls["ResumeWithoutEgressPolicy"]++
		}
		c.resumeLocked(a, ateapiv1.ActorState_ACTOR_STATE_RESUMING)
		resumed = true
		c.bootLocked(k, a)
	case ateapiv1.ActorState_ACTOR_STATE_RUNNING, ateapiv1.ActorState_ACTOR_STATE_RESUMING:
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "actor %q is %s", k.name, a.state)
	}
	return &ateapiv1.ResumeActorResponse{Actor: a.pb(), Resumed: resumed}, nil
}

func (s *controlServer) DeleteActor(_ context.Context, r *ateapiv1.DeleteActorRequest) (*ateapiv1.Actor, error) {
	c := s.c
	c.count("DeleteActor")
	k := key{r.GetActor().GetAtespace(), r.GetActor().GetName()}
	c.mu.Lock()
	a, ok := c.actors[k]
	if !ok {
		c.mu.Unlock()
		return nil, notFound("actor", k.name)
	}
	if c.AsyncDelete {
		a.state = ateapiv1.ActorState_ACTOR_STATE_DELETING
		time.AfterFunc(c.latency(), func() {
			c.mu.Lock()
			if c.actors[k] == a {
				delete(c.actors, k)
				delete(c.policies, k) // ON DELETE CASCADE
			}
			c.mu.Unlock()
		})
	} else {
		delete(c.actors, k)
		delete(c.policies, k) // the policy row cascades with the actor row (atepg 000001_initial.sql)
	}
	out := a.pb()
	c.mu.Unlock()
	a.dropStreams()
	return out, nil
}

func (s *controlServer) CreateTag(_ context.Context, r *ateapiv1.CreateTagRequest) (*ateapiv1.Tag, error) {
	c := s.c
	c.count("CreateTag")
	in := r.GetTag()
	k := key{in.GetMetadata().GetAtespace(), in.GetMetadata().GetName()}
	sk := key{k.atespace, in.GetSourceActor().GetName()}
	c.mu.Lock()
	h := c.tagHolds[sk]
	delete(c.tagHolds, sk)
	c.mu.Unlock()
	if h != nil { // the reply and the tag wait (HoldNextCreateTag)
		close(h.held)
		<-h.release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	src, ok := c.actors[sk]
	if !ok {
		return nil, notFound("actor", in.GetSourceActor().GetName())
	}
	if src.state != ateapiv1.ActorState_ACTOR_STATE_SUSPENDED || len(src.snapshots) == 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "actor %q is %s: only a suspended actor can be tagged", src.meta.Name, src.state)
	}
	if _, ok := c.tags[k]; ok {
		return nil, status.Errorf(codes.AlreadyExists, "tag %q exists", k.name)
	}
	snap := proto.Clone(src.snapshots[len(src.snapshots)-1]).(*ateapiv1.Snapshot)
	snap.Uuid = c.newUID("snap")
	snap.Owner = ateapiv1.SnapshotOwner_SNAPSHOT_OWNER_TAG
	snap.DurableSnapshot.Object.SnapshotUri = "fake://" + k.atespace + "/tags/" + k.name
	t := &ateapiv1.Tag{
		Metadata:    &ateapiv1.ResourceMetadata{Atespace: k.atespace, Name: k.name, Uid: c.newUID("tag"), CreateTime: timestamppb.Now()},
		Scope:       in.GetScope(),
		SourceActor: &ateapiv1.ObjectRef{Atespace: k.atespace, Name: src.meta.Name},
		Status:      &ateapiv1.TagStatus{Snapshot: snap, ActorTemplateUid: c.templates[src.template].GetMetadata().GetUid()},
	}
	c.tags[k] = t
	if src.auth != nil {
		c.tagAuth[k] = src.auth.Clone()
	}
	return proto.Clone(t).(*ateapiv1.Tag), nil
}

func (s *controlServer) GetTag(_ context.Context, r *ateapiv1.GetTagRequest) (*ateapiv1.Tag, error) {
	c := s.c
	c.count("GetTag")
	k := key{r.GetTag().GetAtespace(), r.GetTag().GetName()}
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tags[k]
	if !ok {
		return nil, notFound("tag", k.name)
	}
	return proto.Clone(t).(*ateapiv1.Tag), nil
}
